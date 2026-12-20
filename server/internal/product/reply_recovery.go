package product

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/fault"
)

type RetryReplyResult struct {
	RunID string `json:"run_id"`
}

// Keep the snapshot and the command's eligibility decision in sync.
const replyRetryContext = `input.id IS NOT NULL AND (cr.digest_session_hash IS NOT NULL OR u.memory_epoch=cr.memory_epoch)`

const replyRecovery = `CASE
 WHEN EXISTS(SELECT 1 FROM messages outcome WHERE outcome.source_run_id=r.id AND outcome.role='assistant' AND outcome.body IS NOT NULL) THEN 'sync'
 WHEN cr.digest_session_hash IS NOT NULL AND (
    NOT EXISTS(SELECT 1 FROM sessions ss WHERE ss.user_id=cr.user_id AND ss.token_hash=cr.digest_session_hash AND NOT ss.revoked AND ss.expires_at>now())
    OR EXISTS(SELECT 1 FROM messages newer WHERE newer.user_id=cr.user_id AND newer.conversation_id=cr.conversation_id
       AND newer.role='user' AND newer.seq>(SELECT seq FROM messages WHERE id=cr.input_message_id))) THEN 'none'
 WHEN EXISTS(SELECT 1 FROM tool_operations op WHERE op.run_id=r.id AND op.user_id=cr.user_id AND (op.state='unknown' OR op.disputed)) THEN 'review_operation'
 WHEN input.reply_to IS NOT NULL AND NOT EXISTS(SELECT 1 FROM messages WHERE id=input.reply_to
     AND user_id=cr.user_id AND conversation_id=cr.conversation_id AND ` + visibleSuggestion + `) THEN 'none'
 WHEN o.state='failed' AND o.body IS NOT NULL AND o.deadline>now() AND cr.occurrence_id IS NULL AND ` + replyRetryContext + `
  AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.user_id=cr.user_id AND j.dedupe_key='reply-publish:'||r.id::text) THEN 'retry_publication'
 WHEN (r.state='failed' OR o.state='failed') AND EXISTS(SELECT 1 FROM tool_operations op WHERE op.run_id=r.id AND op.user_id=cr.user_id) THEN 'review_operation'
 WHEN r.state='failed' AND EXISTS(SELECT 1 FROM memories m WHERE m.user_id=cr.user_id AND m.source_message_id=cr.input_message_id AND m.status='candidate') THEN 'review_suggestion'
 WHEN r.state='failed' AND cr.occurrence_id IS NULL AND cr.target_task_id IS NULL AND o.run_id IS NULL AND ` + replyRetryContext + `
  AND NOT EXISTS(SELECT 1 FROM memories m WHERE m.user_id=cr.user_id AND m.source_message_id=cr.input_message_id) THEN 'retry_reply'
 WHEN o.state IN ('pending','committed') THEN 'sync'
 ELSE 'none' END`

func (s *Service) RetryReply(ctx context.Context, p Session, conversation, previous string) (RetryReplyResult, error) {
	if !isID(conversation) || !isID(previous) {
		return RetryReplyResult{}, fault.Invalid
	}
	conversation = strings.ToLower(conversation)
	previous = strings.ToLower(previous)
	return withTx(ctx, s.pool, func(tx pgx.Tx) (RetryReplyResult, error) {
		epoch, err := s.auth.CheckUserTx(ctx, tx, p)
		if err != nil {
			return RetryReplyResult{}, err
		}
		var contextVersion int64
		err = tx.QueryRow(ctx, `SELECT context_version FROM conversations WHERE id=$1 AND user_id=$2 FOR UPDATE`, conversation, p.UserID).Scan(&contextVersion)
		if err != nil {
			return RetryReplyResult{}, notFound(err)
		}
		var input, recovery string
		var isDigest bool
		err = tx.QueryRow(ctx, `SELECT input.id::text,cr.digest_session_hash IS NOT NULL,`+replyRecovery+`
   FROM conversation_runs cr JOIN runs r ON r.id=cr.run_id
   JOIN messages input ON input.id=cr.input_message_id AND input.user_id=cr.user_id AND input.conversation_id=cr.conversation_id AND input.body IS NOT NULL
   JOIN user_control u ON u.user_id=cr.user_id
   LEFT JOIN prepared_outputs o ON o.run_id=r.id
   WHERE cr.user_id=$1 AND cr.conversation_id=$2 AND cr.run_id=$3 AND `+replyRetryContext, p.UserID, conversation, previous).Scan(&input, &isDigest, &recovery)
		if err != nil {
			return RetryReplyResult{}, notFound(err)
		}
		var result RetryReplyResult
		err = tx.QueryRow(ctx, `SELECT run_id::text FROM conversation_runs WHERE retry_of_run_id=$1 AND user_id=$2 AND conversation_id=$3`, previous, p.UserID, conversation).Scan(&result.RunID)
		if !errors.Is(err, pgx.ErrNoRows) {
			return result, err
		}
		var publicationRetried bool
		err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE user_id=$1 AND dedupe_key='reply-publish:'||$2)`, p.UserID, previous).Scan(&publicationRetried)
		if err != nil {
			return result, err
		}
		if publicationRetried {
			return RetryReplyResult{RunID: previous}, nil
		}
		if isDigest {
			if err := checkDigestRun(ctx, tx, p.UserID, previous); err != nil {
				return result, err
			}
		}
		if recovery == "retry_publication" {
			var deadline time.Time
			err = tx.QueryRow(ctx, `UPDATE prepared_outputs SET state='pending' WHERE run_id=$1 AND user_id=$2 AND state='failed' AND body IS NOT NULL AND deadline>now() RETURNING deadline`, previous, p.UserID).Scan(&deadline)
			if errors.Is(err, pgx.ErrNoRows) {
				return result, fault.Conflict
			}
			if err != nil {
				return result, err
			}
			return RetryReplyResult{RunID: previous}, job(ctx, tx, p.UserID, "publish", "reply-publish:"+previous, Object{"run_id": previous}, deadline)
		}
		if recovery != "retry_reply" {
			return result, fault.Conflict
		}
		if s.model == nil {
			return result, ErrModelUnavailable
		}
		spec := agent.Spec{
			Aggregate: "chat:" + input, Profile: mainProfile, MaxSteps: 8, MaxCost: s.model.maxCost, Deadline: time.Now().Add(mainRunTTL),
		}
		var digestSession []byte
		if isDigest {
			spec = digestSpec(conversation, s.model.maxCost)
			digestSession = p.TokenHash
		}
		result.RunID, err = s.runtime.CreateTx(ctx, tx, p.UserID, epoch, spec)
		if err != nil {
			return result, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO conversation_runs(run_id,user_id,conversation_id,input_message_id,context_version,memory_epoch,retry_of_run_id,digest_session_hash)
   SELECT $1,$2,$3,$4,$5,memory_epoch,$6,$7 FROM user_control WHERE user_id=$2`, result.RunID, p.UserID, conversation, input, contextVersion, previous, digestSession)
		if err != nil {
			return result, err
		}
		_, err = addEvent(ctx, tx, p.UserID, conversation, "run_state_changed", Object{"run_id": result.RunID, "run_version": 1, "state": "queued", "publication_state": "pending"})
		return result, err
	})
}
