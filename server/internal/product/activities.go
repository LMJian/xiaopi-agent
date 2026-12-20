package product

import (
	"context"

	"personal-agent/server/internal/fault"
)

// Activities projects current facts. Neither prompts nor model output are copied
// into the feed. The run ID breaks timestamp ties without a second event log.
func (s *Service) Activities(ctx context.Context, p Session, cursor string) (Object, error) {
	if cursor != "" && !isID(cursor) {
		return nil, fault.Invalid
	}
	rows, err := s.pool.Query(ctx, `WITH page AS MATERIALIZED (
        SELECT cr.run_id, cr.user_id, cr.created_at, cr.conversation_id, r.profile, r.state, po.state AS publication,
            coalesce(answer.id, input.id) AS message_id, answer.id AS answer_id, answer.version,
            coalesce(cr.target_task_id, oc.task_id) AS task_id
        FROM conversation_runs cr JOIN runs r ON r.user_id=cr.user_id AND r.id=cr.run_id
        LEFT JOIN prepared_outputs po ON po.run_id=r.id AND po.user_id=cr.user_id
        LEFT JOIN messages input ON input.id=cr.input_message_id AND input.user_id=cr.user_id
            AND input.conversation_id=cr.conversation_id AND input.body IS NOT NULL
        LEFT JOIN messages answer ON answer.source_run_id=r.id AND answer.role='assistant'
            AND answer.user_id=cr.user_id AND answer.conversation_id=cr.conversation_id AND answer.body IS NOT NULL
        LEFT JOIN task_occurrences oc ON oc.id=cr.occurrence_id AND oc.user_id=cr.user_id
        WHERE cr.user_id=$1 AND (NULLIF($2,'') IS NULL OR (cr.created_at,cr.run_id) <
            (SELECT created_at,run_id FROM conversation_runs WHERE user_id=$1 AND run_id=NULLIF($2,'')::uuid))
            AND (input.id IS NOT NULL OR answer.id IS NOT NULL OR (oc.id IS NOT NULL AND r.profile<>'proactive-v1')
                OR (cr.input_message_id IS NULL AND (po.state='pending' OR r.state NOT IN ('succeeded','failed','canceled'))))
        ORDER BY cr.created_at DESC,cr.run_id DESC LIMIT $3)
        SELECT p.run_id::text, (extract(epoch from p.created_at)*1000)::bigint, p.profile,
            CASE WHEN op.disputed OR op.state='unknown' THEN 'unknown'
                 WHEN op.state='awaiting_approval' AND op.expires_at<=now() THEN 'expired'
                 WHEN op.state='awaiting_approval' AND p.state='waiting_approval' THEN 'waiting_approval'
                 WHEN op.state IN ('ready','executing') THEN 'waiting_device'
                 WHEN op.state='succeeded' AND op.action='calendar.create' THEN 'calendar_saved'
                 WHEN op.state IN ('failed','canceled') THEN op.state
                 WHEN p.answer_id IS NOT NULL THEN CASE WHEN EXISTS(
                     SELECT 1 FROM message_receipts mr WHERE mr.user_id=p.user_id AND mr.message_id=p.answer_id
                     AND mr.message_version=p.version AND mr.stage='displayed') THEN 'displayed' ELSE 'published' END
                 WHEN p.publication='pending' THEN 'running'
                 WHEN p.publication='failed' THEN 'failed'
                 ELSE p.state END,
            p.conversation_id::text,p.message_id::text,coalesce(p.task_id,t.id)::text,op.id::text,op.action
        FROM page p
        LEFT JOIN LATERAL (SELECT o.* FROM run_waits w JOIN tool_operations o ON o.wait_id=w.id
            WHERE w.run_id=p.run_id AND o.run_id=p.run_id AND o.user_id=p.user_id
              AND o.action IN ('calendar.create','task.create') ORDER BY o.created_at DESC,o.id DESC LIMIT 1) op ON true
        LEFT JOIN tasks t ON t.creation_operation_id=op.id AND t.user_id=p.user_id
        ORDER BY p.created_at DESC,p.run_id DESC`, p.UserID, cursor, pageSize+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Object, 0, pageSize)
	page := Object{}
	for rows.Next() {
		var run, profile, state, conversation string
		var message, task, operation, action *string
		var created int64
		if err := rows.Scan(&run, &created, &profile, &state, &conversation, &message, &task, &operation, &action); err != nil {
			return nil, err
		}
		if len(items) == pageSize {
			page["next_cursor"] = items[pageSize-1]["run_id"]
			break
		}
		if action != nil {
			profile = *action
		}
		items = append(items, Object{"run_id": run, "created_at_ms": created, "kind": profile, "state": state,
			"conversation_id": conversation, "message_id": message, "task_id": task, "operation_id": operation})
	}
	page["items"] = items
	return page, rows.Err()
}
