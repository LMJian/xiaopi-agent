package product

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
)

type taskEvent struct {
	Key        string `json:"key"`
	Kind       string `json:"kind"`
	Reason     string `json:"reason"`
	Occurrence string `json:"occurrence"`
	Run        string `json:"run"`
	Operation  string `json:"operation"`
	Message    string `json:"message"`
}

type TimelineItem struct {
	Seq        int64   `json:"seq"`
	Kind       string  `json:"kind"`
	Recorded   int64   `json:"recorded_at_ms"`
	Reason     string  `json:"reason"`
	Occurrence *string `json:"occurrence_id"`
	Operation  *string `json:"operation_id"`
	Message    *string `json:"result_message_id"`
}

func checkReadSession(ctx context.Context, tx pgx.Tx, p Session) error {
	var valid bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users u WHERE u.id=$1 AND u.active AND
  (($3='' AND EXISTS(SELECT 1 FROM sessions s WHERE s.user_id=u.id AND s.token_hash=$2 AND NOT s.revoked AND s.expires_at>now())) OR
   ($3<>'' AND EXISTS(SELECT 1 FROM device_tokens token JOIN devices d ON d.id=token.device_id WHERE token.token_hash=$2 AND d.id=NULLIF($3,'')::uuid AND d.user_id=u.id AND d.active AND NOT token.revoked AND token.expires_at>now()))))`, p.UserID, p.TokenHash, p.DeviceID).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return fault.Unauthorized
	}
	return nil
}

type timelineEntry struct {
	Task  string    `json:"task"`
	Event taskEvent `json:"event"`
}

func appendTaskEvents(ctx context.Context, tx pgx.Tx, owner string, entries []timelineEntry) error {
	if len(entries) == 0 {
		return nil
	}
	if _, err := auth.Lock(ctx, tx, owner, false); err != nil {
		return err
	}
	var active bool
	if err := tx.QueryRow(ctx, `SELECT active FROM users WHERE id=$1`, owner).Scan(&active); err != nil {
		return err
	}
	if !active {
		return nil
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		event := entry.Event
		if !isID(entry.Task) || len(event.Key) == 0 || len(event.Key) > 160 || len(event.Kind) == 0 || len(event.Kind) > 48 || len(event.Reason) > 48 {
			return fault.Invalid
		}
		ids = append(ids, entry.Task)
	}
	if err := lockTaskRows(ctx, tx, owner, ids); err != nil {
		return err
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	var valid bool
	err = tx.QueryRow(ctx, `WITH refs AS (
  SELECT (value->>'task')::uuid AS task_id,NULLIF(value->'event'->>'occurrence','')::uuid AS occurrence_id,
   NULLIF(value->'event'->>'run','')::uuid AS run_id,NULLIF(value->'event'->>'operation','')::uuid AS operation_id,
   NULLIF(value->'event'->>'message','')::uuid AS message_id FROM jsonb_array_elements($2::jsonb)
 ) SELECT COALESCE(bool_and(
 EXISTS(SELECT 1 FROM tasks t WHERE t.user_id=$1 AND t.id=refs.task_id) AND
 (occurrence_id IS NULL OR EXISTS(SELECT 1 FROM task_occurrences oc WHERE oc.user_id=$1 AND oc.task_id=refs.task_id AND oc.id=refs.occurrence_id)) AND
 (run_id IS NULL OR EXISTS(SELECT 1 FROM conversation_runs cr JOIN task_occurrences oc ON oc.id=cr.occurrence_id WHERE cr.user_id=$1 AND cr.run_id=refs.run_id AND oc.user_id=$1 AND oc.task_id=refs.task_id)) AND
 (operation_id IS NULL OR EXISTS(SELECT 1 FROM tool_operations o JOIN tasks t ON t.user_id=o.user_id WHERE t.user_id=$1 AND t.id=refs.task_id AND o.id=refs.operation_id AND EXISTS(SELECT 1 FROM task_occurrences oc WHERE oc.user_id=t.user_id AND oc.task_id=t.id AND oc.operation_id=o.id))) AND
 (message_id IS NULL OR EXISTS(SELECT 1 FROM messages m JOIN conversation_runs cr ON cr.run_id=m.source_run_id JOIN task_occurrences oc ON oc.id=cr.occurrence_id JOIN tasks t ON t.id=oc.task_id WHERE m.user_id=$1 AND m.id=refs.message_id AND cr.user_id=$1 AND oc.task_id=refs.task_id AND oc.user_id=$1 AND m.conversation_id=t.conversation_id))
 ),false) FROM refs`, owner, data).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return fault.Conflict
	}
	_, err = tx.Exec(ctx, `WITH requested AS (
  SELECT (value->>'task')::uuid AS task_id,value->'event' AS event,ordinality AS ordinal FROM jsonb_array_elements($2::jsonb) WITH ORDINALITY
 ), fresh AS (
  SELECT DISTINCT ON (task_id,event->>'key') task_id,event,ordinal FROM requested f WHERE NOT EXISTS(
   SELECT 1 FROM task_timeline_events e WHERE e.user_id=$1 AND e.task_id=f.task_id AND e.event_key=f.event->>'key')
  ORDER BY task_id,event->>'key',ordinal
 ), numbered AS (
  SELECT task_id,event,row_number() OVER(PARTITION BY task_id ORDER BY ordinal,event->>'key') AS event_offset FROM fresh
 ), counts AS (SELECT task_id,count(*) AS amount FROM numbered GROUP BY task_id), changed AS (
  UPDATE tasks t SET timeline_seq=t.timeline_seq+c.amount FROM counts c WHERE t.user_id=$1 AND t.id=c.task_id RETURNING t.id,t.timeline_seq-c.amount AS base
 ) INSERT INTO task_timeline_events(user_id,task_id,seq,event_key,kind,reason,occurrence_id,run_id,operation_id,message_id)
 SELECT $1,n.task_id,c.base+n.event_offset,n.event->>'key',n.event->>'kind',COALESCE(n.event->>'reason',''),NULLIF(n.event->>'occurrence','')::uuid,NULLIF(n.event->>'run','')::uuid,NULLIF(n.event->>'operation','')::uuid,NULLIF(n.event->>'message','')::uuid FROM numbered n JOIN changed c ON c.id=n.task_id`, owner, data)
	return err
}

func appendTaskEvent(ctx context.Context, tx pgx.Tx, owner, task string, event taskEvent) error {
	return appendTaskEvents(ctx, tx, owner, []timelineEntry{{Task: task, Event: event}})
}

func appendRunTaskEvent(ctx context.Context, tx pgx.Tx, owner, run string, event taskEvent) error {
	var task, occurrence string
	var operation *string
	err := tx.QueryRow(ctx, `SELECT t.id::text,oc.id::text,oc.operation_id::text FROM conversation_runs cr JOIN task_occurrences oc ON oc.id=cr.occurrence_id AND oc.user_id=cr.user_id JOIN tasks t ON t.id=oc.task_id AND t.user_id=oc.user_id WHERE cr.run_id=$1 AND cr.user_id=$2 AND ($3<>'attempt_ended' OR EXISTS(SELECT 1 FROM runs r WHERE r.id=cr.run_id AND r.state NOT IN ('succeeded','failed','canceled')))`, run, owner, event.Kind).Scan(&task, &occurrence, &operation)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	event.Run, event.Occurrence = run, occurrence
	if event.Operation == "" && operation != nil {
		event.Operation = *operation
	}
	return appendTaskEvent(ctx, tx, owner, task, event)
}

func appendOperationTaskEvent(ctx context.Context, tx pgx.Tx, owner, operation string, event taskEvent) error {
	var task, run string
	var occurrence *string
	err := tx.QueryRow(ctx, `SELECT t.id::text,o.run_id::text,oc.id::text FROM tool_operations o JOIN task_occurrences oc ON oc.operation_id=o.id AND oc.user_id=o.user_id JOIN tasks t ON t.id=oc.task_id AND t.user_id=oc.user_id WHERE o.id=$1 AND o.user_id=$2`, operation, owner).Scan(&task, &run, &occurrence)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	event.Operation = operation
	if occurrence != nil {
		event.Occurrence = *occurrence
		event.Run = run
	}
	return appendTaskEvent(ctx, tx, owner, task, event)
}

func (s *Service) recordRunTerminal(ctx context.Context, tx pgx.Tx, owner, run, state, reason string) error {
	if err := s.reconcileGoalRun(ctx, tx, owner, run, state); err != nil {
		return err
	}
	if reason == "" {
		reason = state
	}
	return appendRunTaskEvent(ctx, tx, owner, run, taskEvent{Key: "run-ended:" + run, Kind: "attempt_ended", Reason: reason})
}

func lockTaskRows(ctx context.Context, tx pgx.Tx, owner string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id FROM tasks WHERE user_id=$1 AND id=ANY($2::uuid[]) ORDER BY id FOR UPDATE`, owner, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

func (s *Service) TaskTimeline(ctx context.Context, p Session, task string, afterText, limitText string) (Object, error) {
	if !isID(task) {
		return nil, fault.NotFound
	}
	after, err := timelineCursor(afterText, 0)
	if err != nil {
		return nil, err
	}
	requested, err := timelineCursor(limitText, 20)
	if err != nil {
		return nil, err
	}
	if requested < 1 || requested > 50 {
		return nil, fault.New(400, "invalid_cursor")
	}
	limit := int(requested)
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = checkReadSession(ctx, tx, p); err != nil {
		return nil, err
	}
	var last int64
	err = tx.QueryRow(ctx, `SELECT timeline_seq FROM tasks WHERE user_id=$1 AND id=$2`, p.UserID, task).Scan(&last)
	if err != nil {
		return nil, notFound(err)
	}
	rows, err := tx.Query(ctx, `SELECT e.seq,e.kind,(extract(epoch FROM e.recorded_at)*1000)::bigint,e.reason,
 CASE WHEN EXISTS(SELECT 1 FROM task_occurrences oc WHERE oc.id=e.occurrence_id AND oc.user_id=e.user_id AND oc.task_id=e.task_id) THEN e.occurrence_id::text END,
 CASE WHEN EXISTS(SELECT 1 FROM tool_operations o JOIN tasks t ON t.id=e.task_id WHERE o.id=e.operation_id AND o.user_id=e.user_id AND EXISTS(SELECT 1 FROM task_occurrences oc WHERE oc.task_id=t.id AND oc.user_id=t.user_id AND oc.operation_id=o.id)) THEN e.operation_id::text END,
 CASE WHEN EXISTS(SELECT 1 FROM messages m JOIN conversation_runs cr ON cr.run_id=m.source_run_id JOIN task_occurrences oc ON oc.id=cr.occurrence_id JOIN tasks t ON t.id=e.task_id WHERE m.id=e.message_id AND m.user_id=e.user_id AND cr.user_id=e.user_id AND oc.task_id=e.task_id AND oc.user_id=e.user_id AND m.conversation_id=t.conversation_id AND m.body IS NOT NULL) THEN e.message_id::text END
 FROM task_timeline_events e WHERE e.user_id=$1 AND e.task_id=$2 AND e.seq>$3 ORDER BY e.seq LIMIT $4`, p.UserID, task, after, limit)
	if err != nil {
		return nil, err
	}
	items := []TimelineItem{}
	for rows.Next() {
		var item TimelineItem
		if err = rows.Scan(&item.Seq, &item.Kind, &item.Recorded, &item.Reason, &item.Occurrence, &item.Operation, &item.Message); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, item)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	var next *int64
	if len(items) > 0 {
		seq := items[len(items)-1].Seq
		next = &seq
	}
	return Object{"last_seq": last, "items": items, "next_after_seq": next}, nil
}

func timelineCursor(value string, defaultValue int64) (int64, error) {
	if value == "" {
		return defaultValue, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed < 0 {
		return 0, fault.New(400, "invalid_cursor")
	}
	return parsed, nil
}

func (s *Service) timelineMaintenance(ctx context.Context, tx pgx.Tx, owner string) error {
	// All facts are read while user_control is held and recorded in the same
	// transaction as the existing maintenance transitions. Batching avoids one
	// counter update per receipt or an unbounded number of metadata round trips.
	rows, err := tx.Query(ctx, `SELECT t.id::text,t.version+1 FROM tasks t WHERE t.user_id=$1 AND t.lifecycle_state='open' AND t.expires_at<=now() ORDER BY t.id`, owner)
	if err != nil {
		return err
	}
	entries := []timelineEntry{}
	for rows.Next() {
		var task string
		var version int64
		if err = rows.Scan(&task, &version); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, timelineEntry{Task: task, Event: taskEvent{Key: "task-expired:" + task + ":" + strconv.FormatInt(version, 10), Kind: "task_expired", Reason: "deadline"}})
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `SELECT t.id::text,oc.id::text,cr.run_id::text,a.id::text,a.version+1,o.id::text FROM approvals a JOIN tool_operations o ON o.id=a.operation_id JOIN conversation_runs cr ON cr.run_id=o.run_id JOIN task_occurrences oc ON oc.id=cr.occurrence_id JOIN tasks t ON t.id=oc.task_id WHERE a.user_id=$1 AND o.user_id=$1 AND cr.user_id=$1 AND oc.user_id=$1 AND t.user_id=$1 AND a.state='pending' AND a.expires_at<=now() ORDER BY t.id,a.id`, owner)
	if err != nil {
		return err
	}
	for rows.Next() {
		var task, occ, run, approval, op string
		var version int64
		if err = rows.Scan(&task, &occ, &run, &approval, &version, &op); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, timelineEntry{Task: task, Event: taskEvent{Key: "approval:" + approval + ":" + strconv.FormatInt(version, 10), Kind: "approval_decided", Reason: "expired", Occurrence: occ, Run: run, Operation: op}})
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `SELECT t.id::text,oc.id::text,cr.run_id::text,o.id::text,o.version+1,o.state FROM tool_operations o JOIN conversation_runs cr ON cr.run_id=o.run_id JOIN task_occurrences oc ON oc.id=cr.occurrence_id JOIN tasks t ON t.id=oc.task_id WHERE o.user_id=$1 AND cr.user_id=$1 AND oc.user_id=$1 AND t.user_id=$1 AND o.state IN ('awaiting_approval','ready','executing') AND o.expires_at<=now() ORDER BY t.id,o.id`, owner)
	if err != nil {
		return err
	}
	for rows.Next() {
		var task, occ, run, op, state string
		var version int64
		if err = rows.Scan(&task, &occ, &run, &op, &version, &state); err != nil {
			rows.Close()
			return err
		}
		reason := "canceled"
		if state == "executing" {
			reason = "unknown"
		}
		entries = append(entries, timelineEntry{Task: task, Event: taskEvent{Key: "operation-result:" + op + ":" + strconv.FormatInt(version, 10), Kind: "operation_result", Reason: reason, Occurrence: occ, Run: run, Operation: op}})
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `SELECT t.id::text,oc.id::text,cr.run_id::text,n.id::text,n.message_id::text FROM notifications n JOIN messages m ON m.id=n.message_id JOIN conversation_runs cr ON cr.run_id=m.source_run_id JOIN task_occurrences oc ON oc.id=cr.occurrence_id JOIN tasks t ON t.id=oc.task_id WHERE n.user_id=$1 AND m.user_id=$1 AND cr.user_id=$1 AND oc.user_id=$1 AND t.user_id=$1 AND n.state='pending' AND n.deadline<=now() ORDER BY t.id,n.id`, owner)
	if err != nil {
		return err
	}
	for rows.Next() {
		var task, occ, run, notification, message string
		if err = rows.Scan(&task, &occ, &run, &notification, &message); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, timelineEntry{Task: task, Event: taskEvent{Key: "notification:" + notification, Kind: "notification_failed", Reason: "deadline", Occurrence: occ, Run: run, Message: message}})
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `SELECT t.id::text FROM tasks t WHERE t.user_id=$1 AND (
 (t.active_run_id IS NOT NULL AND EXISTS(SELECT 1 FROM runs r LEFT JOIN prepared_outputs p ON p.run_id=r.id WHERE r.id=t.active_run_id AND (r.state IN ('failed','canceled') OR r.state='succeeded' AND p.state IN ('suppressed','failed') OR t.expires_at<=now()))) OR
 (t.lifecycle_state IN ('open','expired') AND t.expires_at<=now() AND EXISTS(SELECT 1 FROM subscriptions sub WHERE sub.task_id=t.id AND sub.state<>'retired'))
 ) ORDER BY t.id`, owner)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		ids = append(ids, entry.Task)
	}
	for rows.Next() {
		var task string
		if err = rows.Scan(&task); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, task)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	if err = lockTaskRows(ctx, tx, owner, ids); err != nil {
		return err
	}
	return appendTaskEvents(ctx, tx, owner, entries)
}

// Source invalidation supplies its exact Run set. Historical terminal Runs are
// excluded from attempt-ended facts, while newly revoked permissions keep their
// own operation versions and share the surrounding invalidation transaction.
type timelineCancellation struct {
	Reason          string
	Approvals       bool
	OperationStates []string
}

func timelineInvalidation(ctx context.Context, tx pgx.Tx, owner string, runs []string, scope timelineCancellation) error {
	if len(runs) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT oc.task_id::text,oc.id::text,cr.run_id::text FROM conversation_runs cr JOIN task_occurrences oc ON oc.id=cr.occurrence_id JOIN runs r ON r.id=cr.run_id WHERE cr.user_id=$1 AND oc.user_id=$1 AND cr.run_id=ANY($2::uuid[]) AND r.state NOT IN ('succeeded','failed','canceled') ORDER BY oc.task_id,cr.run_id`, owner, runs)
	if err != nil {
		return err
	}
	entries := []timelineEntry{}
	for rows.Next() {
		var task, occ, run string
		if err = rows.Scan(&task, &occ, &run); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, timelineEntry{Task: task, Event: taskEvent{Key: "run-ended:" + run, Kind: "attempt_ended", Reason: scope.Reason, Occurrence: occ, Run: run}})
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	rows, err = tx.Query(ctx, `SELECT oc.task_id::text,oc.id::text,cr.run_id::text,o.id::text,o.version+1 FROM tool_operations o JOIN conversation_runs cr ON cr.run_id=o.run_id JOIN task_occurrences oc ON oc.id=cr.occurrence_id WHERE o.user_id=$1 AND cr.user_id=$1 AND oc.user_id=$1 AND o.run_id=ANY($2::uuid[]) AND o.state=ANY($3::text[]) ORDER BY oc.task_id,o.id`, owner, runs, scope.OperationStates)
	if err != nil {
		return err
	}
	for rows.Next() {
		var task, occ, run, operation string
		var version int64
		if err = rows.Scan(&task, &occ, &run, &operation, &version); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, timelineEntry{Task: task, Event: taskEvent{Key: "operation-result:" + operation + ":" + strconv.FormatInt(version, 10), Kind: "operation_result", Reason: "canceled", Occurrence: occ, Run: run, Operation: operation}})
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	if scope.Approvals {
		rows, err = tx.Query(ctx, `SELECT oc.task_id::text,oc.id::text,cr.run_id::text,o.id::text,a.id::text,a.version+1 FROM approvals a JOIN tool_operations o ON o.id=a.operation_id JOIN conversation_runs cr ON cr.run_id=o.run_id JOIN task_occurrences oc ON oc.id=cr.occurrence_id WHERE a.user_id=$1 AND o.user_id=$1 AND cr.user_id=$1 AND oc.user_id=$1 AND o.run_id=ANY($2::uuid[]) AND a.state='pending' ORDER BY oc.task_id,a.id`, owner, runs)
		if err != nil {
			return err
		}
		for rows.Next() {
			var task, occ, run, operation, approval string
			var version int64
			if err = rows.Scan(&task, &occ, &run, &operation, &approval, &version); err != nil {
				rows.Close()
				return err
			}
			entries = append(entries, timelineEntry{Task: task, Event: taskEvent{Key: "approval:" + approval + ":" + strconv.FormatInt(version, 10), Kind: "approval_decided", Reason: "canceled", Occurrence: occ, Run: run, Operation: operation}})
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return err
		}
	}
	return appendTaskEvents(ctx, tx, owner, entries)
}

func (s *Service) recordIdentityRevoked(ctx context.Context, tx pgx.Tx, owner string) error {
	if err := retireDigests(ctx, tx, owner, "", "identity_revoked"); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT oc.task_id::text,oc.id::text,r.id::text FROM runs r JOIN conversation_runs cr ON cr.run_id=r.id JOIN task_occurrences oc ON oc.id=cr.occurrence_id WHERE r.user_id=$1 AND cr.user_id=$1 AND oc.user_id=$1 AND r.state NOT IN ('succeeded','failed','canceled') AND (NOT EXISTS(SELECT 1 FROM users u WHERE u.id=r.user_id AND u.active) OR (r.origin_device IS NOT NULL AND NOT EXISTS(SELECT 1 FROM devices d WHERE d.id=r.origin_device AND d.active AND d.registration_version=r.device_version))) ORDER BY oc.task_id,r.id`, owner)
	if err != nil {
		return err
	}
	entries := []timelineEntry{}
	for rows.Next() {
		var task, occurrence, run string
		if err = rows.Scan(&task, &occurrence, &run); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, timelineEntry{Task: task, Event: taskEvent{Key: "run-ended:" + run, Kind: "attempt_ended", Reason: "identity_revoked", Occurrence: occurrence, Run: run}})
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	return appendTaskEvents(ctx, tx, owner, entries)
}
