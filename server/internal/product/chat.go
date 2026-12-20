package product

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
)

const pageSize = 32
const conversationWireLimit = 1 << 20
const conversationActionBytes = 512 << 10

// Reserve space for at least one message, including its duplicated text and JSON escaping.
const snapshotMessageReserve = 128 << 10
const snapshotCursorReserve = 96
const mainProfile = "main"

type Conversation struct {
	DigestSourceCount int    `json:"digest_source_count,omitempty"`
	ID                string `json:"conversation_id"`
	Seq               int64  `json:"last_event_seq"`
	Context           int64  `json:"context_version"`
	Title             string `json:"title,omitempty"`
	Preview           string `json:"preview,omitempty"`
	Updated           int64  `json:"updated_at_ms,omitempty"`
}
type Message struct {
	SchemaVersion int       `json:"schema_version"`
	ID            string    `json:"message_id"`
	Version       int64     `json:"message_version"`
	Conversation  string    `json:"conversation_id"`
	Role          string    `json:"role"`
	Seq           int64     `json:"seq"`
	ClientID      *string   `json:"client_message_id,omitempty"`
	SourceRun     *string   `json:"source_run_id,omitempty"`
	ReplyTo       *string   `json:"in_reply_to_message_id,omitempty"`
	Candidate     *string   `json:"candidate_id,omitempty"`
	Blocks        []Object  `json:"blocks"`
	Text          string    `json:"fallback_text"`
	Created       time.Time `json:"created_at"`
}
type Accepted struct {
	UserMessageID   string `json:"user_message_id"`
	RunID           string `json:"run_id"`
	ClientMessageID string `json:"client_message_id"`
}
type PostMessage struct {
	SuggestionID string            `json:"suggestion_message_id,omitempty"`
	Continuation *TaskContinuation `json:"task_continuation,omitempty"`
	ClientID     string            `json:"client_message_id"`
	Content      string            `json:"content"`
	TargetTask   string            `json:"target_task_id,omitempty"`
}
type Event struct {
	Seq     int64  `json:"seq"`
	Kind    string `json:"type"`
	Payload Object `json:"payload"`
}

func (s *Service) CreateConversation(ctx context.Context, p Session, conversation string) (Conversation, error) {
	if !isID(conversation) {
		return Conversation{}, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Conversation, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return Conversation{}, err
		}
		_, err := tx.Exec(ctx, `INSERT INTO conversations(id,user_id) VALUES($1,$2) ON CONFLICT(id) DO NOTHING`, conversation, p.UserID)
		if err != nil {
			return Conversation{}, err
		}
		var c Conversation
		err = tx.QueryRow(ctx, `SELECT id::text,event_seq,context_version FROM conversations WHERE id=$1 AND user_id=$2`, conversation, p.UserID).Scan(&c.ID, &c.Seq, &c.Context)
		return c, notFound(err)
	})
}

func (s *Service) Conversations(ctx context.Context, p Session, cursor string) (Object, error) {
	if cursor != "" && !isID(cursor) {
		return nil, fault.Invalid
	}
	rows, err := s.pool.Query(ctx, `WITH page AS MATERIALIZED (
        SELECT id,user_id,event_seq,context_version,created_at FROM conversations WHERE user_id=$1
        AND (NULLIF($2,'') IS NULL OR (created_at,id)<
            (SELECT created_at,id FROM conversations WHERE user_id=$1 AND id=NULLIF($2,'')::uuid))
        ORDER BY created_at DESC,id DESC LIMIT $3
    ), numbered AS (
        SELECT page.*,row_number() OVER (ORDER BY created_at DESC,id DESC) AS ordinal FROM page
    )
    SELECT c.id::text,c.event_seq,c.context_version,
        first_message.id::text,first_message.body,last_message.id::text,last_message.body,
        COALESCE(last_message.created_at,c.created_at),
        (SELECT count(*) FROM conversation_digest_sources d WHERE d.conversation_id=c.id AND d.user_id=c.user_id)
        FROM numbered c
        LEFT JOIN LATERAL (SELECT m.id,m.body FROM messages m WHERE m.user_id=c.user_id AND m.conversation_id=c.id
            AND c.ordinal<$3 AND m.role='user' AND m.body IS NOT NULL ORDER BY m.seq LIMIT 1) first_message ON true
        LEFT JOIN LATERAL (SELECT m.id,m.body,m.created_at FROM messages m WHERE m.user_id=c.user_id AND m.conversation_id=c.id
            AND c.ordinal<$3 AND m.body IS NOT NULL ORDER BY m.seq DESC LIMIT 1) last_message ON true
        ORDER BY c.created_at DESC,c.id DESC`, p.UserID, cursor, pageSize+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Conversation, 0, pageSize)
	for rows.Next() {
		var item Conversation
		var firstID, lastID *string
		var firstBody, lastBody []byte
		var updated time.Time
		if err = rows.Scan(&item.ID, &item.Seq, &item.Context, &firstID, &firstBody, &lastID, &lastBody, &updated, &item.DigestSourceCount); err != nil {
			return nil, err
		}
		item.Title = "新对话"
		item.Updated = updated.UnixMilli()
		if firstID != nil {
			plain, e := s.open(p.UserID, item.ID, "message:"+*firstID, firstBody)
			if e != nil {
				return nil, e
			}
			item.Title = summaryText(string(plain), 80)
		}
		if lastID != nil {
			plain, e := s.open(p.UserID, item.ID, "message:"+*lastID, lastBody)
			if e != nil {
				return nil, e
			}
			item.Preview = summaryText(string(plain), 160)
			if firstID == nil {
				item.Title = "小皮的建议"
			}
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(items) > pageSize {
		return Object{"items": items[:pageSize], "next_cursor": items[pageSize-1].ID}, nil
	}
	return Object{"items": items}, nil
}

func (s *Service) Post(ctx context.Context, p Session, conversation string, in PostMessage) (Accepted, error) {
	return s.post(ctx, p, conversation, in, nil)
}

func (s *Service) post(ctx context.Context, p Session, conversation string, in PostMessage, sources []string) (Accepted, error) {
	content := strings.TrimSpace(in.Content)
	if !isID(conversation) || !isID(in.ClientID) || len(content) == 0 || utf8.RuneCountInString(content) > 8192 ||
		(in.TargetTask != "" && !isID(in.TargetTask)) {
		return Accepted{}, fault.Invalid
	}
	// The message scope must match PostgreSQL's lowercase UUID on read.
	conversation = strings.ToLower(conversation)
	profile := mainProfile
	created := false
	out, err := withTx(ctx, s.pool, func(tx pgx.Tx) (Accepted, error) {
		epoch, err := s.auth.CheckUserTx(ctx, tx, p)
		if err != nil {
			return Accepted{}, err
		}
		newDigest := false
		if sources != nil {
			tag, err := tx.Exec(ctx, `INSERT INTO conversations(id,user_id) VALUES($1,$2) ON CONFLICT(id) DO NOTHING`, conversation, p.UserID)
			if err != nil {
				return Accepted{}, err
			}
			newDigest = tag.RowsAffected() == 1
		}
		var contextVersion int64
		var isDigest bool
		err = tx.QueryRow(ctx, `SELECT context_version,EXISTS(SELECT 1 FROM conversation_digest_sources WHERE user_id=$1 AND conversation_id=$2)
             FROM conversations WHERE user_id=$1 AND id=$2 FOR UPDATE`, p.UserID, conversation).Scan(&contextVersion, &isDigest)
		if err != nil {
			return Accepted{}, notFound(err)
		}
		out := Accepted{ClientMessageID: in.ClientID}
		var existing []byte
		hash := digest(in)
		if sources != nil {
			hash = digest([]any{in, sources})
		}
		err = tx.QueryRow(ctx, `SELECT id::text,source_run_id::text,content_digest FROM messages WHERE user_id=$1 AND conversation_id=$2 AND client_message_id=$3`, p.UserID, conversation, in.ClientID).Scan(&out.UserMessageID, &out.RunID, &existing)
		if err == nil {
			if !bytes.Equal(existing, hash) {
				return Accepted{}, fault.Conflict
			}
			return out, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return Accepted{}, err
		}
		if sources != nil {
			if !newDigest {
				return Accepted{}, fault.Conflict
			}
			if err := bindDigestSources(ctx, tx, p.UserID, conversation, sources); err != nil {
				return Accepted{}, err
			}
		}
		if in.SuggestionID != "" {
			if isDigest || newDigest || in.Continuation != nil || in.TargetTask != "" || !isID(in.SuggestionID) {
				return Accepted{}, fault.Invalid
			}
			if _, err = s.quotedSuggestion(ctx, tx, p.UserID, conversation, in.SuggestionID); err != nil {
				return Accepted{}, err
			}
		}
		if isDigest || newDigest {
			if in.TargetTask != "" || in.Continuation != nil || utf8.RuneCountInString(in.Content) > 500 {
				return Accepted{}, fault.Invalid
			}
			profile = digestProfile
			if !newDigest {
				if err := replaceDigest(ctx, tx, p.UserID, conversation); err != nil {
					return Accepted{}, err
				}
			}
		}
		if in.TargetTask != "" {
			var exists bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=$1 AND user_id=$2 AND conversation_id=$3)`, in.TargetTask, p.UserID, conversation).Scan(&exists)
			if err != nil {
				return Accepted{}, err
			}
			if !exists {
				return Accepted{}, fault.NotFound
			}
		}
		if s.model == nil {
			return Accepted{}, ErrModelUnavailable
		}
		binding, err := s.bindContinuation(ctx, tx, p, conversation, in)
		if err != nil {
			return Accepted{}, err
		}

		out.UserMessageID = id()
		cipher, err := s.seal(p.UserID, conversation, "message:"+out.UserMessageID, []byte(content))
		if err != nil {
			return Accepted{}, err
		}
		aggregate := "chat:" + out.UserMessageID
		if binding.mode == "revise" {
			aggregate = "task:" + binding.task
		}
		spec := agent.Spec{Aggregate: aggregate, Profile: profile, MaxSteps: 8, MaxCost: s.model.maxCost, Deadline: binding.deadline}
		var digestSession []byte
		if profile == digestProfile {
			spec = digestSpec(conversation, s.model.maxCost)
			digestSession = p.TokenHash
		}
		out.RunID, err = s.runtime.CreateTx(ctx, tx, p.UserID, epoch, spec)
		if err != nil {
			return Accepted{}, err
		}
		if binding.mode == "revise" {
			if _, err = tx.Exec(ctx, `INSERT INTO task_occurrences(id,user_id,task_id,trigger_key,trigger_version,window_key,state,run_id,deadline) VALUES($1,$2,$3,'continuation',$4,$5,'running',$6,$7)`, binding.occurrence, p.UserID, binding.task, binding.version, out.UserMessageID, out.RunID, binding.deadline); err != nil {
				return Accepted{}, err
			}
			if _, err = tx.Exec(ctx, `UPDATE tasks SET active_run_id=$2 WHERE id=$1 AND user_id=$3`, binding.task, out.RunID, p.UserID); err != nil {
				return Accepted{}, err
			}
		}
		created = true
		seq, err := addEvent(ctx, tx, p.UserID, conversation, "message_committed", Object{"message_id": out.UserMessageID, "message_version": 1})
		if err != nil {
			return Accepted{}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO messages(id,user_id,conversation_id,client_message_id,role,source_run_id,seq,body,content_digest,reply_to)
            VALUES($1,$2,$3,$4,'user',$5,$6,$7,$8,NULLIF($9,'')::uuid)`, out.UserMessageID, p.UserID, conversation, in.ClientID, out.RunID, seq, cipher, hash, in.SuggestionID)
		if err != nil {
			return Accepted{}, err
		}
		_, err = tx.Exec(ctx, `UPDATE conversations SET context_version=context_version+1 WHERE id=$1`, conversation)
		if err != nil {
			return Accepted{}, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO conversation_runs(run_id,user_id,conversation_id,input_message_id,context_version,memory_epoch,target_task_id,task_continuation_mode,occurrence_id,task_version,digest_session_hash)
            VALUES($1,$2,$3,$4,$5,(SELECT memory_epoch FROM user_control WHERE user_id=$2),NULLIF($6,'')::uuid,NULLIF($7,''),NULLIF($8,'')::uuid,NULLIF($9::bigint,0),$10)`, out.RunID, p.UserID, conversation, out.UserMessageID, contextVersion+1, binding.task, binding.mode, binding.occurrence, binding.version, digestSession)
		if err != nil {
			return Accepted{}, err
		}
		if binding.mode == "revise" {
			if err = appendRunTaskEvent(ctx, tx, p.UserID, out.RunID, taskEvent{Key: "continuation:" + binding.occurrence, Kind: "continuation_accepted"}); err != nil {
				return Accepted{}, err
			}
		}
		_, err = addEvent(ctx, tx, p.UserID, conversation, "run_state_changed", Object{"run_id": out.RunID, "run_version": 1, "state": "queued", "publication_state": "pending"})
		return out, err
	})
	if err == nil && created {
		jobs.Observe(jobs.WithObservation(ctx, jobs.Lease{RunID: out.RunID, Profile: profile}), "run_queued", "message_id", out.UserMessageID)
	}
	return out, err
}

const messageColumns = `id::text,version,conversation_id::text,role,seq,client_message_id::text,source_run_id::text,reply_to::text,created_at,body,(SELECT c.id::text FROM candidates c WHERE c.message_id=messages.id AND c.state='published')`

func (s *Service) readMessage(row pgx.Row, owner string) (Message, error) {
	var m Message
	var encrypted []byte
	err := row.Scan(&m.ID, &m.Version, &m.Conversation, &m.Role, &m.Seq, &m.ClientID, &m.SourceRun, &m.ReplyTo, &m.Created, &encrypted, &m.Candidate)
	if err != nil {
		return m, notFound(err)
	}
	if encrypted == nil {
		return m, fault.NotFound
	}
	data, err := s.open(owner, m.Conversation, "message:"+m.ID, encrypted)
	if err != nil {
		return m, err
	}
	m.SchemaVersion = 1
	m.Text = string(data)
	m.Blocks = []Object{{"block_id": "text", "type": "text", "text": m.Text}}
	return m, nil
}

func (s *Service) Message(ctx context.Context, p Session, conversation, mid string) (Message, error) {
	if !isID(conversation) || !isID(mid) {
		return Message{}, fault.NotFound
	}
	return s.readMessage(s.pool.QueryRow(ctx, `SELECT `+messageColumns+` FROM messages WHERE user_id=$1 AND conversation_id=$2 AND id=$3 AND body IS NOT NULL`, p.UserID, conversation, mid), p.UserID)
}

func (s *Service) Snapshot(ctx context.Context, p Session, conversation, cursor, after string) (Object, error) {
	if !isID(conversation) {
		return nil, fault.NotFound
	}
	conversation = strings.ToLower(conversation)
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var seq, version, floor int64
	var digestCount int
	err = tx.QueryRow(ctx, `SELECT event_seq,context_version,history_floor,
        (SELECT count(*) FROM conversation_digest_sources WHERE user_id=$1 AND conversation_id=$2)
        FROM conversations WHERE user_id=$1 AND id=$2`, p.UserID, conversation).Scan(&seq, &version, &floor, &digestCount)
	if err != nil {
		return nil, notFound(err)
	}
	offset := int64(0)
	if after != "" {
		if cursor != "" {
			return nil, fault.Invalid
		}
		offset, err = strconv.ParseInt(after, 10, 64)
		if err != nil || offset < 0 || offset > seq {
			return nil, fault.Invalid
		}
	}
	if cursor != "" {
		parts := strings.Split(cursor, ":")
		if len(parts) != 3 {
			return nil, fault.Invalid
		}
		observed, e1 := strconv.ParseInt(parts[0], 10, 64)
		captured, e2 := strconv.ParseInt(parts[1], 10, 64)
		start, e3 := strconv.ParseInt(parts[2], 10, 64)
		if e1 != nil || e2 != nil || e3 != nil || observed < 0 || observed > seq || start < 0 || start > observed {
			return nil, fault.Invalid
		}
		if captured != version || observed < floor {
			return nil, fault.Conflict
		}
		seq, offset = observed, start
	}
	rows, err := tx.Query(ctx, `SELECT `+messageColumns+` FROM messages WHERE user_id=$1 AND conversation_id=$2 AND body IS NOT NULL AND seq>$3 AND seq<=$4 ORDER BY seq LIMIT $5`, p.UserID, conversation, offset, seq, pageSize+1)
	if err != nil {
		return nil, err
	}
	messages := make([]Message, 0, pageSize)
	for rows.Next() {
		m, e := s.readMessage(rows, p.UserID)
		if e != nil {
			rows.Close()
			return nil, e
		}
		messages = append(messages, m)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	rrows, err := tx.Query(ctx, `SELECT r.id::text,r.version,r.state,r.reason,
        COALESCE(o.state,CASE WHEN r.state IN ('canceled','failed','succeeded') THEN 'suppressed' ELSE 'pending' END),
        cr.input_message_id::text,cr.retry_of_run_id::text,`+replyRecovery+`,
        CASE WHEN a.id IS NOT NULL THEN jsonb_build_object(
          'approval',jsonb_build_object('approval_id',a.id,'version',a.version,'operation_id',action.id,
            'arguments_digest',action.arguments_digest,'state',CASE
              WHEN a.state='pending' AND (a.expires_at<=now() OR r.deadline<=now()) THEN 'expired'
              WHEN a.state='pending' AND (action.state<>'awaiting_approval' OR r.state IN ('succeeded','failed','canceled')) THEN 'canceled'
              WHEN a.state='approved' THEN 'allowed' ELSE a.state END,
            'expires_at_ms',(extract(epoch FROM a.expires_at)*1000)::bigint,
            'action',action.action,'origin_device_id',action.device_id),
          'operation',jsonb_build_object('operation_id',action.id,'version',action.version,'state',action.state,
            'disputed',action.disputed,'result_provenance',action.result_provenance),
          'task_id',t.id) END, action.arguments
        FROM conversation_runs cr JOIN runs r ON r.id=cr.run_id LEFT JOIN prepared_outputs o ON o.run_id=r.id
        JOIN user_control u ON u.user_id=cr.user_id
        LEFT JOIN messages input ON input.id=cr.input_message_id AND input.user_id=cr.user_id
          AND input.conversation_id=cr.conversation_id AND input.body IS NOT NULL AND input.seq>$3 AND input.seq<=$4
        LEFT JOIN LATERAL (SELECT op.* FROM run_waits w JOIN tool_operations op ON op.wait_id=w.id
          WHERE w.run_id=r.id AND op.run_id=r.id AND op.user_id=cr.user_id AND input.id IS NOT NULL
          AND op.action IN ('calendar.create','task.create') ORDER BY op.id LIMIT 1) action ON true
        LEFT JOIN approvals a ON a.operation_id=action.id AND a.user_id=cr.user_id
        LEFT JOIN tasks t ON t.creation_operation_id=action.id AND t.user_id=cr.user_id AND t.conversation_id=cr.conversation_id
        WHERE cr.user_id=$1 AND cr.conversation_id=$2 ORDER BY cr.created_at DESC,cr.run_id DESC LIMIT 64`, p.UserID, conversation, floor, seq)
	if err != nil {
		return nil, err
	}
	defer rrows.Close()
	runs := make([]Object, 0)
	actionBytes := conversationActionBytes
	for rrows.Next() {
		var runID, state, reason, publication, recovery string
		var input, retry *string
		var v int64
		var projection, encrypted []byte
		if err = rrows.Scan(&runID, &v, &state, &reason, &publication, &input, &retry, &recovery, &projection, &encrypted); err != nil {
			return nil, err
		}
		run := Object{"run_id": runID, "run_version": v, "state": state, "reason": reason, "publication_state": publication,
			"input_message_id": input, "retry_of_run_id": retry, "recovery": recovery}
		if len(projection) > 0 && actionBytes > 0 {
			var action struct {
				Approval  Approval
				Operation Operation
				TaskID    *string `json:"task_id"`
			}
			if err := json.Unmarshal(projection, &action); err != nil {
				return nil, err
			}
			if len(encrypted) > 0 {
				raw, err := s.open(p.UserID, action.Approval.Operation, "arguments", encrypted)
				if err != nil {
					return nil, err
				}
				action.Approval.Arguments = json.RawMessage(raw)
			}
			fact := Object{"approval": action.Approval, "operation": action.Operation}
			if action.TaskID != nil {
				fact["task_id"] = *action.TaskID
			}
			wire, err := json.Marshal(fact)
			if err != nil {
				return nil, err
			}
			const fieldOverhead = len(",\"action\":")
			if len(wire)+fieldOverhead <= actionBytes {
				actionBytes -= len(wire) + fieldOverhead
				run["action"] = json.RawMessage(wire)
			}
		}
		runs = append(runs, run)
	}
	if err = rrows.Err(); err != nil {
		return nil, err
	}
	rrows.Close()
	drafts, err := s.drafts(ctx, tx, p.UserID, conversation)
	if err != nil {
		return nil, err
	}
	out := Object{"conversation_id": conversation, "snapshot_seq": seq, "context_version": version,
		"runs": runs, "draft_snapshots": drafts[:0], "messages": messages[:0]}
	if digestCount > 0 {
		out["digest_source_count"] = digestCount
	}
	if cursor == "" {
		draft, err := s.visibleCalendarDraft(ctx, tx, p.UserID, conversation, floor, seq)
		if err != nil {
			return nil, err
		}
		if draft != nil {
			out["calendar_draft"] = draft
		}
	}
	envelope, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	remaining := conversationWireLimit - len(envelope) - snapshotCursorReserve
	draftCount, draftBytes, err := jsonPrefix(drafts, remaining-snapshotMessageReserve, len(drafts))
	if err != nil {
		return nil, err
	}
	out["draft_snapshots"] = drafts[:draftCount]
	count, _, err := jsonPrefix(messages, remaining-draftBytes, pageSize)
	if err != nil {
		return nil, err
	}
	if count < len(messages) {
		if count == 0 {
			return nil, fault.New(503, "snapshot_message_too_large")
		}
		out["next_cursor"] = fmt.Sprintf("%d:%d:%d", seq, version, messages[count-1].Seq)
	}
	out["messages"] = messages[:count]
	return out, tx.Commit(ctx)
}

// jsonPrefix budgets a slice within preallocated JSON array brackets.
func jsonPrefix[T any](items []T, remaining, limit int) (count, used int, err error) {
	for _, item := range items[:min(limit, len(items))] {
		wire, err := json.Marshal(item)
		if err != nil {
			return 0, 0, err
		}
		size := len(wire)
		if count > 0 {
			size++ // comma
		}
		if size > remaining-used {
			break
		}
		count++
		used += size
	}
	return count, used, nil
}

func (s *Service) Events(ctx context.Context, p Session, conversation string, after int64) ([]Event, error) {
	if !isID(conversation) {
		return nil, fault.NotFound
	}
	conversation = strings.ToLower(conversation)
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var floor, head int64
	err = tx.QueryRow(ctx, `SELECT history_floor,event_seq FROM conversations WHERE user_id=$1 AND id=$2`, p.UserID, conversation).Scan(&floor, &head)
	if err != nil {
		return nil, notFound(err)
	}
	if after < floor {
		return nil, fault.New(410, "snapshot_required")
	}
	if after > head {
		return nil, fault.Invalid
	}
	rows, err := tx.Query(ctx, `SELECT seq,kind,payload FROM conversation_events WHERE user_id=$1 AND conversation_id=$2 AND seq>$3 ORDER BY seq LIMIT 64`, p.UserID, conversation, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	events := make([]Event, 0)
	for rows.Next() {
		var event Event
		if err = rows.Scan(&event.Seq, &event.Kind, &event.Payload); err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	ids := make([]string, 0, len(events))
	for _, event := range events {
		if event.Kind == "message_committed" {
			if mid, ok := event.Payload["message_id"].(string); ok {
				ids = append(ids, mid)
			}
		}
	}
	if len(ids) > 0 {
		msgRows, e := tx.Query(ctx, `SELECT `+messageColumns+` FROM messages WHERE user_id=$1 AND conversation_id=$2
            AND id::text=ANY($3::text[]) AND body IS NOT NULL`, p.UserID, conversation, ids)
		if e != nil {
			return nil, e
		}
		byID := map[string]Message{}
		for msgRows.Next() {
			message, e := s.readMessage(msgRows, p.UserID)
			if e != nil {
				msgRows.Close()
				return nil, e
			}
			byID[message.ID] = message
		}
		e = msgRows.Err()
		msgRows.Close()
		if e != nil {
			return nil, e
		}
		for i := range events {
			if events[i].Kind != "message_committed" {
				continue
			}
			mid, _ := events[i].Payload["message_id"].(string)
			if m, ok := byID[mid]; ok {
				raw, _ := json.Marshal(m)
				if e = json.Unmarshal(raw, &events[i].Payload); e != nil {
					return nil, e
				}
			} else {
				events[i].Kind = "redacted"
				events[i].Payload = Object{}
			}
		}
	}
	if err = s.fillDraftEvents(ctx, tx, p.UserID, conversation, events); err != nil {
		return nil, err
	}
	return events, tx.Commit(ctx)
}

func SSE(events []Event) []byte {
	var body bytes.Buffer
	for _, event := range events {
		data, _ := json.Marshal(event)
		frame := fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", event.Seq, event.Kind, data)
		if body.Len()+len(frame) > conversationWireLimit {
			break
		}
		body.WriteString(frame)
	}
	if body.Len() == 0 {
		body.WriteString(": idle\n\n")
	}
	return body.Bytes()
}

func (s *Service) drafts(ctx context.Context, tx pgx.Tx, owner, conversation string) ([]Object, error) {
	rows, err := tx.Query(ctx, `SELECT d.run_id::text,r.version,d.version,d.fragment_seq,d.body,'draft:'||d.run_id::text AS key,cr.created_at
   FROM run_drafts d JOIN conversation_runs cr ON cr.run_id=d.run_id
   JOIN runs r ON r.id=d.run_id JOIN user_control u ON u.user_id=d.user_id
   WHERE d.user_id=$1 AND cr.conversation_id=$2 AND d.body IS NOT NULL AND r.state='running' AND r.deadline>now()
   AND cr.memory_epoch=u.memory_epoch
   UNION ALL
   SELECT p.run_id::text,r.version,COALESCE(d.version,1),GREATEST(COALESCE(d.fragment_seq,0),1),p.body,'prepared:'||p.run_id::text,p.created_at
   FROM prepared_outputs p JOIN conversation_runs cr ON cr.run_id=p.run_id
   JOIN runs r ON r.id=p.run_id LEFT JOIN run_drafts d ON d.run_id=r.id WHERE p.user_id=$1 AND cr.conversation_id=$2
   AND p.state='pending' AND p.body IS NOT NULL AND p.deadline>now() AND r.profile=$3 AND cr.occurrence_id IS NULL
   ORDER BY created_at LIMIT 12`, owner, conversation, mainProfile)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	drafts := []Object{}
	for rows.Next() {
		var run, key string
		var version, draftVersion, seq int64
		var stored time.Time
		var cipher []byte
		if err = rows.Scan(&run, &version, &draftVersion, &seq, &cipher, &key, &stored); err != nil {
			return nil, err
		}
		content, err := s.open(owner, conversation, key, cipher)
		if err != nil {
			return nil, err
		}
		drafts = append(drafts, Object{"run_id": run, "run_version": version, "draft_version": draftVersion, "fragment_seq": seq, "text": string(content)})
	}
	return drafts, rows.Err()
}

func summaryText(text string, limit int) string {
	normalized := strings.Join(strings.Fields(text), " ")
	runes := []rune(normalized)
	if len(runes) > limit {
		return string(runes[:limit])
	}
	return normalized
}

func (s *Service) Suggestions(ctx context.Context, p Session, cursor string) (Object, error) {
	if cursor != "" && !isID(cursor) {
		return nil, fault.Invalid
	}
	if cursor != "" {
		var visible bool
		err := s.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM messages m JOIN candidates c ON c.message_id=m.id
            JOIN tasks t ON t.id=c.task_id WHERE m.id=$1 AND m.user_id=$2 AND c.user_id=$2
            AND t.user_id=$2 AND t.topic_key='task-review' AND c.state='published' AND m.body IS NOT NULL)`, cursor, p.UserID).Scan(&visible)
		if err != nil {
			return nil, err
		}
		if !visible {
			return nil, fault.NotFound
		}
	}
	rows, err := s.pool.Query(ctx, `SELECT `+messageColumns+` FROM messages WHERE user_id=$1 AND body IS NOT NULL
        AND EXISTS(SELECT 1 FROM candidates c JOIN tasks t ON t.id=c.task_id WHERE c.message_id=messages.id
          AND c.user_id=$1 AND t.user_id=$1 AND t.topic_key='task-review' AND c.state='published')
        AND (NULLIF($2,'') IS NULL OR (created_at,id)<(SELECT m.created_at,m.id FROM messages m WHERE m.user_id=$1 AND m.id=NULLIF($2,'')::uuid))
        ORDER BY messages.created_at DESC,messages.id DESC LIMIT $3`, p.UserID, cursor, pageSize+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Message, 0, pageSize)
	for rows.Next() {
		item, e := s.readMessage(rows, p.UserID)
		if e != nil {
			return nil, e
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(items) > pageSize {
		return Object{"items": items[:pageSize], "next_cursor": items[pageSize-1].ID}, nil
	}
	return Object{"items": items}, nil
}
