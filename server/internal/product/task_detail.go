package product

import (
	"encoding/json"
	"time"
)

type TaskAttempt struct {
	ID               string  `json:"occurrence_id"`
	RunID            *string `json:"run_id,omitempty"`
	OperationID      *string `json:"operation_id,omitempty"`
	OperationVersion *int64  `json:"operation_version,omitempty"`
	ApprovalID       *string `json:"approval_id,omitempty"`
}
type DeviceTrigger struct {
	EventID    string `json:"event_id"`
	DispatchID string `json:"dispatch_id"`
	UpdatedAt  int64  `json:"updated_at_ms"`
	State      string `json:"state"`
}
type TaskDetail struct {
	DeviceTrigger *DeviceTrigger `json:"device_trigger"`
	Conversation  string         `json:"conversation_id"`
	Stage         string         `json:"stage"`
	Actions       []string       `json:"allowed_actions"`
	Latest        *TaskAttempt   `json:"latest_occurrence"`
	ResultMessage *string        `json:"result_message_id"`
}
type taskFacts struct {
	DeviceTrigger    *DeviceTrigger `json:"device_trigger"`
	OperationVersion *int64         `json:"operation_version"`
	Approval         *string        `json:"approval_id"`
	RunState         *string        `json:"run_state"`
	Mode             *string        `json:"mode"`
	ResultMessage    *string        `json:"result_message_id"`
	ReplyVisible     bool           `json:"reply_visible"`
	Active           bool           `json:"active"`
	DeviceValid      bool           `json:"device_valid"`
	CurrentReminder  bool           `json:"current_reminder"`
	CanPublish       bool           `json:"can_publish"`
}

const latestTaskOperation = `(SELECT oc.operation_id FROM task_occurrences oc WHERE oc.task_id=tasks.id AND oc.user_id=tasks.user_id ORDER BY oc.created_at DESC,oc.id DESC LIMIT 1)`
const latestTaskRun = `(SELECT oc.run_id FROM task_occurrences oc WHERE oc.task_id=tasks.id AND oc.user_id=tasks.user_id ORDER BY oc.created_at DESC,oc.id DESC LIMIT 1)`
const deviceTriggerFact = `,'device_trigger',(SELECT jsonb_build_object('event_id',d.event_id,'dispatch_id',d.id,
   'state',CASE WHEN shown.recorded_at IS NOT NULL THEN 'displayed' WHEN m.id IS NOT NULL THEN 'published'
    WHEN d.state='skipped' THEN 'skipped' WHEN d.state='pending' THEN 'queued'
    WHEN r.state IN ('failed','canceled') OR p.state IN ('failed','suppressed','committed') THEN 'failed' ELSE 'running' END,
   'updated_at_ms',(extract(epoch from GREATEST(d.updated_at,m.created_at,shown.recorded_at))*1000)::bigint)
  FROM subscriptions sub
  JOIN LATERAL (SELECT x.* FROM event_dispatches x WHERE x.subscription_id=sub.id AND x.user_id=tasks.user_id
      ORDER BY x.created_at DESC,x.id DESC LIMIT 1) d ON true
  LEFT JOIN conversation_runs original ON original.run_id=d.run_id AND original.user_id=tasks.user_id
  LEFT JOIN task_occurrences attempt ON attempt.id=original.occurrence_id AND attempt.user_id=tasks.user_id AND attempt.task_id=tasks.id
  LEFT JOIN runs r ON r.id=attempt.run_id AND r.user_id=tasks.user_id
  LEFT JOIN prepared_outputs p ON p.run_id=r.id
  LEFT JOIN messages m ON m.source_run_id=r.id AND m.role='assistant' AND m.body IS NOT NULL
  LEFT JOIN task_timeline_events shown ON shown.user_id=tasks.user_id AND shown.task_id=tasks.id
    AND shown.event_key='receipt:'||m.id::text||':'||m.version::text||':displayed'
  WHERE sub.task_id=tasks.id AND sub.user_id=tasks.user_id)`
const taskFactsBase = `,jsonb_build_object(
 'operation_version',(SELECT o.version FROM tool_operations o WHERE o.id=` + latestTaskOperation + `),
 'approval_id',(SELECT a.id::text FROM approvals a JOIN tool_operations o ON o.id=a.operation_id JOIN runs r ON r.id=o.run_id WHERE o.id=` + latestTaskOperation + ` AND a.state='pending' AND a.expires_at>now() AND o.state='awaiting_approval' AND r.deadline>now()),
 'run_state',(SELECT r.state FROM runs r WHERE r.id=` + latestTaskRun + `),
 'mode',(SELECT cr.task_continuation_mode FROM conversation_runs cr WHERE cr.run_id=` + latestTaskRun + `),
 'reply_visible',EXISTS(SELECT 1 FROM messages m WHERE m.source_run_id=` + latestTaskRun + ` AND m.role='assistant' AND m.user_id=tasks.user_id AND m.conversation_id=tasks.conversation_id AND m.body IS NOT NULL),
 'active',tasks.active_run_id IS NOT NULL,
 'device_valid',EXISTS(SELECT 1 FROM devices d WHERE d.id=tasks.origin_device_id AND d.user_id=tasks.user_id AND d.active),
 'current_reminder',tasks.goal_kind='notify' AND EXISTS(SELECT 1 FROM conversation_runs cr WHERE cr.run_id=` + latestTaskRun + ` AND cr.user_id=tasks.user_id AND cr.task_version=tasks.version),
 'result_message_id',(SELECT m.id::text FROM messages m JOIN conversation_runs cr ON cr.run_id=m.source_run_id JOIN task_occurrences oc ON oc.id=cr.occurrence_id WHERE oc.task_id=tasks.id AND oc.user_id=tasks.user_id AND m.user_id=tasks.user_id AND m.conversation_id=tasks.conversation_id AND m.role='assistant' AND m.body IS NOT NULL AND (tasks.goal_kind<>'action' OR EXISTS(SELECT 1 FROM tool_operations o WHERE o.run_id=cr.run_id AND o.user_id=tasks.user_id AND o.state='succeeded' AND NOT o.disputed)) ORDER BY m.seq DESC LIMIT 1),
 'can_publish',EXISTS(SELECT 1 FROM prepared_outputs p WHERE p.run_id=` + latestTaskRun + ` AND p.state='failed' AND p.body IS NOT NULL AND p.deadline>now()) OR
  (tasks.goal_kind='action' AND EXISTS(SELECT 1 FROM tool_operations o JOIN conversation_runs cr ON cr.run_id=o.run_id JOIN messages m ON m.id=cr.input_message_id WHERE o.run_id=` + latestTaskRun + ` AND o.user_id=tasks.user_id AND o.state='succeeded' AND NOT o.disputed AND m.body IS NOT NULL AND NOT EXISTS(SELECT 1 FROM prepared_outputs p WHERE p.run_id=o.run_id)))`

func projectTaskDetail(t Task, raw []byte) (*TaskDetail, error) {
	var facts taskFacts
	if err := json.Unmarshal(raw, &facts); err != nil {
		return nil, err
	}
	d := &TaskDetail{Conversation: t.Conversation, Stage: "working", Actions: []string{}, ResultMessage: facts.ResultMessage, DeviceTrigger: facts.DeviceTrigger}
	d.Actions = append(d.Actions, "review")
	if t.Occurrence != nil {
		d.Latest = &TaskAttempt{ID: *t.Occurrence, RunID: t.LatestRun, OperationID: t.OperationID, OperationVersion: facts.OperationVersion, ApprovalID: facts.Approval}
	}
	operation := ""
	if t.Operation != nil {
		operation = *t.Operation
	}
	runState := ""
	if facts.RunState != nil {
		runState = *facts.RunState
	}
	terminal := runState == "succeeded" || runState == "failed" || runState == "canceled"
	now := time.Now().UnixMilli()
	retryReminder := facts.CurrentReminder && t.Intent == "active" && t.Lifecycle == "open" && t.ExpiresAt > now &&
		(t.Kind == "scheduled" || t.Kind == "event" && facts.DeviceValid) &&
		t.OccurrenceDeadline != nil && *t.OccurrenceDeadline > now &&
		(t.Publication == nil || *t.Publication != "suppressed")
	switch {
	case t.Disputed || operation == "unknown":
		d.Stage = "needs_reconciliation"
		if !t.Disputed && operation == "unknown" {
			d.Actions = append(d.Actions, "reconcile")
		}
		return d, nil
	case operation == "executing":
		d.Stage = "working"
		return d, nil
	case facts.CanPublish && (retryReminder || t.Goal == "action" && terminal && t.Intent == "active" && t.Lifecycle == "completed" && operation == "succeeded"):
		d.Stage = "publication_failed"
		d.Actions = append(d.Actions, "retry_publication")
		return d, nil
	case t.Intent == "canceled":
		d.Stage = "canceled"
		return d, nil
	case t.Lifecycle == "expired" || t.Lifecycle == "open" && t.ExpiresAt <= now:
		d.Stage = "expired"
		return d, nil
	case t.Lifecycle == "completed":
		d.Stage = "completed"
		if facts.ResultMessage == nil && t.Publication != nil && *t.Publication == "pending" {
			d.Stage = "working"
		}
		return d, nil
	}
	if t.Kind == "proactive_topic" {
		if t.Intent == "paused" {
			d.Stage = "paused"
		} else {
			d.Stage = "waiting_condition"
		}
		return d, nil
	}
	if t.Intent == "paused" {
		d.Stage = "paused"
		d.Actions = append(d.Actions, "cancel")
		if t.Kind != "event" || facts.DeviceValid {
			d.Actions = append(d.Actions, "resume")
		}
	} else {
		d.Actions = append(d.Actions, "pause", "cancel")
		switch {
		case t.Kind == "one_off" && !facts.DeviceValid && (operation == "awaiting_approval" || operation == "ready" || runState == "canceled"):
			d.Stage = "blocked"
		case facts.Approval != nil:
			d.Stage = "awaiting_approval"
			d.Actions = append(d.Actions, "open_approval")
		case operation == "ready":
			d.Stage = "waiting_device"
		case facts.Mode != nil && *facts.Mode == "revise" && operation == "" && runState == "succeeded" && facts.ReplyVisible:
			d.Stage = "needs_input"
		case runState == "failed" || t.OccurrenceState != nil && *t.OccurrenceState == "failed" || operation == "canceled":
			d.Stage = "failed"
		case t.Kind == "scheduled" && !facts.Active:
			d.Stage = "waiting_schedule"
		case t.Kind == "event" && !facts.Active:
			d.Stage = "waiting_condition"
			if !facts.DeviceValid || t.Listener != nil && (*t.Listener == "blocked" || *t.Listener == "device_inactive") {
				d.Stage = "blocked"
			}
		}
	}
	if t.Kind == "scheduled" || t.Kind == "event" && (t.Intent == "paused" || facts.DeviceValid) {
		d.Actions = append(d.Actions, "edit_reminder")
	}
	if retryReminder && t.OccurrenceState != nil && *t.OccurrenceState == "failed" && !facts.Active {
		d.Actions = append(d.Actions, "retry_compute")
	}
	if facts.DeviceValid && t.Intent == "active" && t.Kind == "one_off" && t.Goal == "action" && t.Occurrence != nil && (operation == "awaiting_approval" || operation == "ready" || terminal && (operation == "canceled" || operation == "")) {
		d.Actions = append(d.Actions, "revise")
	}
	return d, nil
}
