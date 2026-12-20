package product

import (
	"context"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
)

type DeleteHistory struct {
	Version int64  `json:"expected_context_version"`
	Through int64  `json:"up_to_seq"`
	Key     string `json:"idempotency_key"`
}

func (s *Service) ClearHistory(ctx context.Context, p Session, cid string, in DeleteHistory) (Object, error) {
	if !isID(cid) || !isID(in.Key) || in.Through < 0 || in.Version < 0 {
		return nil, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Object, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return nil, err
		}
		scope := "history-clear:" + cid
		if v, ok, err := commandReplay(ctx, tx, p.UserID, scope, in.Key, in); err != nil || ok {
			return v, err
		}
		var version, seq int64
		err := tx.QueryRow(ctx, `SELECT context_version,event_seq FROM conversations WHERE id=$1 AND user_id=$2 FOR UPDATE`, cid, p.UserID).Scan(&version, &seq)
		if err != nil {
			return nil, notFound(err)
		}
		if version != in.Version {
			return nil, fault.Conflict
		}
		if in.Through > seq {
			return nil, fault.Invalid
		}
		// Cancel runs that could carry deleted context, plus copies from previous tool/model steps.
		for _, q := range []string{
			`UPDATE messages SET body=NULL WHERE user_id=$1 AND conversation_id=$2 AND seq <= $3`,
			`DELETE FROM conversation_events WHERE user_id=$1 AND conversation_id=$2 AND seq <= $3`,
			`DELETE FROM calendar_drafts WHERE user_id=$1 AND conversation_id=$2 AND $3>=0`,
			`UPDATE conversations SET history_floor=GREATEST(history_floor,$3),context_version=context_version+1 WHERE user_id=$1 AND id=$2`,
		} {
			if _, err = tx.Exec(ctx, q, p.UserID, cid, in.Through); err != nil {
				return nil, err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE memories SET status='revoked',content=NULL,version=version+1
            WHERE user_id=$1 AND source_conversation_id=$2 AND status<>'revoked' AND source_message_id IN
            (SELECT id FROM messages WHERE user_id=$1 AND conversation_id=$2 AND seq<=$3)`, p.UserID, cid, in.Through)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() > 0 {
			if err = s.invalidateMemory(ctx, tx, p.UserID); err != nil {
				return nil, err
			}
		}
		derived, err := clearDigestResults(ctx, tx, p.UserID, cid)
		if err != nil {
			return nil, err
		}
		if err = s.cancelConversationRuns(ctx, tx, p.UserID, append(derived, cid)); err != nil {
			return nil, err
		}
		_, err = addEvent(ctx, tx, p.UserID, cid, "history_cleared", Object{"up_to_seq": in.Through, "context_version": version + 1})
		if err != nil {
			return nil, err
		}
		out := Object{"id": cid, "version": version + 1}
		return out, saveCommand(ctx, tx, p.UserID, scope, in.Key, in, out)
	})
}

func (s *Service) cancelConversationRuns(ctx context.Context, tx pgx.Tx, owner string, conversations []string) error {
	rows, err := tx.Query(ctx, `SELECT run_id::text FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[])`, owner, conversations)
	if err != nil {
		return err
	}
	runs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if err = timelineInvalidation(ctx, tx, owner, runs, timelineCancellation{Reason: "source_changed", Approvals: true, OperationStates: []string{"proposed", "awaiting_approval", "ready"}}); err != nil {
		return err
	}

	for _, q := range []string{
		`UPDATE runs SET state='canceled',version=version+1,reason='history_cleared',result=NULL,lease_token=NULL WHERE id IN (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[])) AND state NOT IN ('succeeded','failed','canceled')`,
		`UPDATE jobs SET state='canceled' WHERE run_id IN (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[])) AND state IN ('queued','leased')`,
		`UPDATE run_waits SET state='canceled' WHERE run_id IN (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[])) AND state IN ('preparing','ready')`,
		`UPDATE approvals SET state='canceled',version=version+1 WHERE user_id=$1 AND state='pending' AND
      operation_id IN (SELECT id FROM tool_operations WHERE run_id IN (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[])))`,
		`UPDATE tool_operations SET state='canceled',version=version+1 WHERE user_id=$1 AND state IN ('proposed','awaiting_approval','ready')
      AND run_id IN (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[]))`,
		`DELETE FROM run_slots WHERE run_id IN (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[]))`,
		`DELETE FROM run_drafts WHERE user_id=$1 AND run_id IN (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[]))`,
		`UPDATE candidates SET state='canceled',proposal=NULL WHERE user_id=$1 AND state IN ('pending_review','reviewing','deferred') AND
          run_id IN (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[]))`,
		`UPDATE prepared_outputs SET body=NULL,state='suppressed' WHERE run_id IN (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[])) AND state IN ('pending','failed')`,
		`UPDATE runs SET result=NULL WHERE id IN (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[]))`,
		`UPDATE model_steps SET result=NULL WHERE run_id IN (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND conversation_id=ANY($2::uuid[]))`,
		`DELETE FROM checkpoints WHERE user_id=$1::text AND run_id IN (SELECT run_id::text FROM conversation_runs WHERE user_id=$1::text::uuid AND conversation_id=ANY($2::uuid[]))`,
	} {
		if _, err := tx.Exec(ctx, q, owner, conversations); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) Erase(ctx context.Context, owner string) error {
	_, err := withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
		if _, err := auth.Lock(ctx, tx, owner, false); err != nil {
			return false, err
		}
		var active bool
		err := tx.QueryRow(ctx, `SELECT active FROM users WHERE id=$1`, owner).Scan(&active)
		if err != nil {
			return false, err
		}
		if active {
			return false, fault.Conflict
		}
		for _, q := range []string{
			`DELETE FROM conversation_digest_sources WHERE user_id=$1`,
			`UPDATE conversation_runs SET digest_session_hash=NULL WHERE user_id=$1 AND digest_session_hash IS NOT NULL`,
			`DELETE FROM goal_progress_entries WHERE user_id=$1`,
			`DELETE FROM goal_progress_tasks WHERE user_id=$1`,
			`DELETE FROM goal_progress_config WHERE user_id=$1`,
			`DELETE FROM task_schedules WHERE user_id=$1`,
			`DELETE FROM goal_review_windows WHERE user_id=$1`,
			`DELETE FROM goals WHERE user_id=$1`,
			`DELETE FROM calendar_drafts WHERE user_id=$1`,
			`UPDATE tasks SET review_ready_at=NULL,review_ready_message_id=NULL WHERE user_id=$1`,
			`DELETE FROM task_timeline_events WHERE user_id=$1`,
			`UPDATE tasks SET timeline_seq=0 WHERE user_id=$1`,
			`UPDATE messages SET body=NULL WHERE user_id=$1`,
			`DELETE FROM proactive_evidence_publications WHERE user_id=$1`,
			`DELETE FROM review_decisions WHERE candidate_id IN (SELECT id FROM candidates WHERE user_id=$1)`,
			`DELETE FROM candidates WHERE user_id=$1`,
			`DELETE FROM notification_tokens WHERE user_id=$1`,
			`DELETE FROM notifications WHERE user_id=$1`,
			`DELETE FROM run_drafts WHERE user_id=$1`,
			`DELETE FROM message_receipts WHERE user_id=$1`,
			`DELETE FROM event_dispatches WHERE user_id=$1`,
			`DELETE FROM events WHERE user_id=$1`,
			`DELETE FROM subscriptions WHERE user_id=$1`,
			`DELETE FROM watches WHERE user_id=$1`,
			`DELETE FROM listener_configs WHERE user_id=$1`,
			`DELETE FROM conversation_events WHERE user_id=$1`,
			`UPDATE prepared_outputs SET body=NULL,state=CASE WHEN state='pending' THEN 'suppressed' ELSE state END WHERE user_id=$1`,
			`UPDATE tasks SET instruction=NULL,intent_state='canceled',active_run_id=NULL WHERE user_id=$1`,
			`DELETE FROM product_commands WHERE user_id=$1`,
			`UPDATE memories SET status='revoked',content=NULL,version=version+1 WHERE user_id=$1 AND status<>'revoked'`,
			`UPDATE approvals SET state='canceled',version=version+1 WHERE user_id=$1 AND state='pending'`,
			`UPDATE tool_operations SET arguments=NULL,result=NULL,resolution_note=NULL,state=CASE WHEN state IN ('ready','awaiting_approval','proposed') THEN 'canceled' WHEN state='executing' THEN 'unknown' ELSE state END WHERE user_id=$1`,
		} {
			if _, err = tx.Exec(ctx, q, owner); err != nil {
				return false, err
			}
		}
		return true, nil
	})
	return err
}
