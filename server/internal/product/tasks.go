package product

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/fault"
)

type Task struct {
	TimelineSeq        int64       `json:"timeline_seq"`
	Detail             *TaskDetail `json:"detail"`
	ID                 string      `json:"task_id"`
	Kind               string      `json:"kind"`
	Goal               string      `json:"goal_kind"`
	Version            int64       `json:"task_version"`
	Intent             string      `json:"intent_state"`
	Lifecycle          string      `json:"lifecycle_state"`
	Device             *string     `json:"origin_device_id,omitempty"`
	ExpiresAt          int64       `json:"expires_at_ms"`
	MaxDelay           int64       `json:"max_delay_ms"`
	Occurrence         *string     `json:"latest_occurrence_id,omitempty"`
	Operation          *string     `json:"operation_state,omitempty"`
	Publication        *string     `json:"publication_state,omitempty"`
	Disputed           bool        `json:"disputed,omitempty"`
	Listener           *string     `json:"listener_state,omitempty"`
	Instruction        string      `json:"instruction,omitempty"`
	Conversation       string      `json:"conversation_id"`
	Created            int64       `json:"created_at_ms"`
	Rule               *Rule       `json:"rule,omitempty"`
	Schedule           *Schedule   `json:"schedule,omitempty"`
	OperationID        *string     `json:"operation_id,omitempty"`
	LatestRun          *string     `json:"latest_run_id,omitempty"`
	OccurrenceState    *string     `json:"latest_occurrence_state,omitempty"`
	OccurrenceDeadline *int64      `json:"latest_occurrence_deadline_ms,omitempty"`
}

const taskColumns = `id::text,kind,goal_kind,version,intent_state,CASE WHEN lifecycle_state='open' AND expires_at<=now() THEN 'expired' ELSE lifecycle_state END,
origin_device_id::text,(extract(epoch FROM expires_at)*1000)::bigint,max_delay_ms`

const taskReadBaseColumns = taskColumns + `,
 (SELECT o.id::text FROM task_occurrences o WHERE o.task_id=tasks.id ORDER BY o.created_at DESC,o.id DESC LIMIT 1),
 (SELECT o.state FROM tool_operations o WHERE o.id=` + latestTaskOperation + ` AND o.action='calendar.create'),
 (SELECT COALESCE(p.state,CASE WHEN t.state='failed' THEN 'failed' ELSE 'pending' END)
    FROM task_occurrences o LEFT JOIN prepared_outputs p ON p.run_id=o.run_id LEFT JOIN runs t ON t.id=o.run_id
    WHERE o.task_id=tasks.id ORDER BY o.created_at DESC,o.id DESC LIMIT 1),
 EXISTS(SELECT 1 FROM tool_operations o WHERE o.id=` + latestTaskOperation + ` AND o.disputed),
 (SELECT CASE WHEN d.active THEN sub.state ELSE 'device_inactive' END FROM subscriptions sub
   JOIN devices d ON d.id=tasks.origin_device_id WHERE sub.task_id=tasks.id),tasks.instruction,tasks.conversation_id::text,(extract(epoch FROM tasks.created_at)*1000)::bigint,
    (SELECT w.rule FROM subscriptions s JOIN watches w ON w.id=s.watch_id WHERE s.task_id=tasks.id AND s.user_id=tasks.user_id
        ORDER BY s.generation DESC,s.id DESC LIMIT 1),
    CASE WHEN tasks.goal_kind='action' THEN ` + latestTaskOperation + `::text END,
    (SELECT o.run_id::text FROM task_occurrences o WHERE o.task_id=tasks.id ORDER BY o.created_at DESC,o.id DESC LIMIT 1),
    (SELECT o.state FROM task_occurrences o WHERE o.task_id=tasks.id ORDER BY o.created_at DESC,o.id DESC LIMIT 1),
    (SELECT (extract(epoch FROM o.deadline)*1000)::bigint FROM task_occurrences o WHERE o.task_id=tasks.id ORDER BY o.created_at DESC,o.id DESC LIMIT 1),
    (SELECT jsonb_build_object('time_zone',q.time_zone,'first_fire_at_ms',(extract(epoch FROM q.first_fire_at)*1000)::bigint,
        'recurrence',q.recurrence,'week_days',q.week_days,'next_fire_at_ms',CASE WHEN tasks.expires_at>now() THEN (extract(epoch FROM q.next_fire_at)*1000)::bigint END)
      FROM task_schedules q WHERE q.task_id=tasks.id AND q.user_id=tasks.user_id)` + taskFactsBase

const taskReadColumns = taskReadBaseColumns + `),tasks.timeline_seq`
const taskWithDeviceColumns = taskReadBaseColumns + deviceTriggerFact + `),tasks.timeline_seq`

func (s *Service) scanTaskDetails(row pgx.Row, owner string) (Task, error) {
	var t Task
	var encrypted, rule, schedule, facts []byte
	err := row.Scan(&t.ID, &t.Kind, &t.Goal, &t.Version, &t.Intent, &t.Lifecycle, &t.Device, &t.ExpiresAt, &t.MaxDelay,
		&t.Occurrence, &t.Operation, &t.Publication, &t.Disputed, &t.Listener, &encrypted, &t.Conversation, &t.Created, &rule, &t.OperationID, &t.LatestRun, &t.OccurrenceState, &t.OccurrenceDeadline, &schedule, &facts, &t.TimelineSeq)
	if err != nil {
		return t, notFound(err)
	}
	if len(rule) > 0 {
		if err = json.Unmarshal(rule, &t.Rule); err != nil {
			return t, err
		}
	}
	if len(schedule) > 0 {
		if err = json.Unmarshal(schedule, &t.Schedule); err != nil {
			return t, err
		}
	}
	if encrypted != nil {
		content, err := s.open(owner, t.ID, "instruction", encrypted)
		if err != nil {
			return t, err
		}
		t.Instruction = string(content)
	}
	t.Detail, err = projectTaskDetail(t, facts)
	return t, err
}

func scanTask(row pgx.Row) (Task, error) {
	var t Task
	err := row.Scan(&t.ID, &t.Kind, &t.Goal, &t.Version, &t.Intent, &t.Lifecycle, &t.Device, &t.ExpiresAt, &t.MaxDelay)
	return t, notFound(err)
}

func needsAttention(detail *TaskDetail) bool {
	switch detail.Stage {
	case "awaiting_approval", "waiting_device", "needs_reconciliation", "publication_failed", "blocked", "needs_input":
		return true
	}
	return slices.Contains(detail.Actions, "retry_compute")
}

func (s *Service) Tasks(ctx context.Context, p Session, cursor, status string) (Object, error) {
	if cursor != "" && !isID(cursor) {
		return nil, fault.Invalid
	}
	scanLimit := pageSize
	switch status {
	case "", "active", "paused", "ended":
	case "attention":
		// Include ended calendar tasks with late results. Bound the extra projections
		// even when few tasks need attention and continue from the last scanned ID.
		scanLimit = 4 * pageSize
	default:
		return nil, fault.Invalid
	}
	rows, err := s.pool.Query(ctx, `SELECT `+taskWithDeviceColumns+` FROM tasks WHERE user_id=$1
      AND (NULLIF($2,'') IS NULL OR (created_at,id)<(SELECT created_at,id FROM tasks WHERE user_id=$1 AND id=NULLIF($2,'')::uuid))
      AND ($4='' OR ($4='attention' AND (goal_kind='action' OR
        (goal_kind='notify' AND intent_state='active' AND lifecycle_state='open' AND expires_at>now())))
        OR $4=CASE WHEN lifecycle_state<>'open' OR expires_at<=now() OR intent_state='canceled'
        THEN 'ended' ELSE intent_state END)
      ORDER BY tasks.created_at DESC,tasks.id DESC LIMIT $3`, p.UserID, cursor, scanLimit+1, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Task, 0, pageSize)
	scanned := 0
	for rows.Next() {
		if scanned == scanLimit || len(items) == pageSize {
			return Object{"items": items, "next_cursor": cursor}, nil
		}
		t, e := s.scanTaskDetails(rows, p.UserID)
		if e != nil {
			return nil, e
		}
		scanned++
		cursor = t.ID
		if status != "attention" || needsAttention(t.Detail) {
			items = append(items, t)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return Object{"items": items}, nil
}
func (s *Service) Task(ctx context.Context, p Session, task string) (Task, error) {
	if !isID(task) {
		return Task{}, fault.NotFound
	}
	return s.scanTaskDetails(s.pool.QueryRow(ctx, `SELECT `+taskWithDeviceColumns+` FROM tasks WHERE user_id=$1 AND id=$2`, p.UserID, task), p.UserID)
}

// Mutation receipts contain metadata. Task reads supply the instruction and rule.
func (s *Service) taskReceipt(ctx context.Context, tx pgx.Tx, owner, task string) (Object, error) {
	t, err := s.scanTaskDetails(tx.QueryRow(ctx, `SELECT `+taskReadColumns+` FROM tasks WHERE user_id=$1 AND id=$2`, owner, task), owner)
	if err != nil {
		return nil, err
	}
	t.Instruction, t.Rule = "", nil
	body, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	var out Object
	err = json.Unmarshal(body, &out)
	return out, err
}

type UpdateTask struct {
	Version int64           `json:"expected_version"`
	Command string          `json:"command"`
	Key     string          `json:"idempotency_key"`
	Changes json.RawMessage `json:"changes,omitempty"`
}

func (s *Service) TaskIntent(ctx context.Context, p Session, task string, in UpdateTask) (Object, error) {
	if !isID(task) || !isID(in.Key) || in.Version < 1 {
		return nil, fault.Invalid
	}
	states := map[string]string{"pause": "paused", "resume": "active", "cancel": "canceled", "update": ""}
	next, ok := states[in.Command]
	if !ok || (in.Command != "update" && len(in.Changes) > 0) {
		return nil, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Object, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return nil, err
		}
		scope := "task-intent:" + task
		if v, ok, err := commandReplay(ctx, tx, p.UserID, scope, in.Key, in); err != nil || ok {
			return v, err
		}
		t, err := scanTask(tx.QueryRow(ctx, `SELECT `+taskColumns+` FROM tasks WHERE id=$1 AND user_id=$2 FOR UPDATE`, task, p.UserID))
		if err != nil {
			return nil, err
		}
		if t.Version != in.Version || t.Intent == "canceled" || t.Lifecycle != "open" || t.Kind == "proactive_topic" {
			return nil, fault.Conflict
		}
		if t.Goal == "action" {
			var protected bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tool_operations o WHERE o.user_id=$1 AND o.id IN (SELECT operation_id FROM task_occurrences WHERE task_id=$2 AND user_id=$1) AND (o.state IN ('executing','unknown') OR o.disputed))`, p.UserID, task).Scan(&protected)
			if err != nil {
				return nil, err
			}
			if protected {
				return nil, fault.Conflict
			}
		}
		saveReceipt := func() (Object, error) {
			out, err := s.taskReceipt(ctx, tx, p.UserID, task)
			if err != nil {
				return nil, err
			}
			return out, saveCommand(ctx, tx, p.UserID, scope, in.Key, in, out)
		}
		if in.Command != "update" && t.Intent == next {
			return saveReceipt()
		}
		if in.Command == "update" {
			next = t.Intent
			if err = s.editReminderTask(ctx, tx, p.UserID, t, in.Changes); err != nil {
				return nil, err
			}
		}
		if err = stopTaskWork(ctx, tx, p.UserID, task); err != nil {
			return nil, err
		}
		t, err = scanTask(tx.QueryRow(ctx, `UPDATE tasks SET intent_state=$3,active_run_id=NULL,version=version+1 WHERE id=$1 AND user_id=$2 RETURNING `+taskColumns, task, p.UserID, next))
		if err != nil {
			return nil, err
		}
		if t.Device != nil && t.Kind == "event" {
			if err = s.taskSubscription(ctx, tx, p.UserID, task, *t.Device, next); err != nil {
				return nil, err
			}
		}
		if t.Kind == "scheduled" && in.Command != "update" {
			schedule, e := readSchedule(ctx, tx, p.UserID, task)
			if e != nil {
				return nil, e
			}
			if err = putSchedule(ctx, tx, p.UserID, task, next, schedule, t.ExpiresAt); err != nil {
				return nil, err
			}
		}
		kind := map[string]string{"pause": "task_paused", "resume": "task_resumed", "cancel": "task_canceled", "update": "task_updated"}[in.Command]
		if err = appendTaskEvent(ctx, tx, p.UserID, task, taskEvent{Key: "task-intent:" + task + ":" + strconv.FormatInt(t.Version, 10), Kind: kind, Reason: "user_request"}); err != nil {
			return nil, err
		}
		return saveReceipt()
	})
}

func (s *Service) editReminderTask(ctx context.Context, tx pgx.Tx, owner string, t Task, raw []byte) error {
	if t.Kind != "event" && t.Kind != "scheduled" {
		return fault.Conflict
	}
	var edits struct {
		Instruction *string        `json:"instruction"`
		Expiry      *int64         `json:"expires_at_ms"`
		Delay       *int64         `json:"max_delay_ms"`
		Schedule    *ScheduleInput `json:"schedule"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&edits); err != nil || (edits.Instruction == nil && edits.Expiry == nil && edits.Delay == nil && edits.Schedule == nil) {
		return fault.Invalid
	}
	if t.Kind == "event" && edits.Schedule != nil {
		return fault.Invalid
	}
	var instruction []byte
	if edits.Instruction != nil {
		value := strings.TrimSpace(*edits.Instruction)
		if value == "" || len(value) > 8192 {
			return fault.Invalid
		}
		var err error
		instruction, err = s.seal(owner, t.ID, "instruction", []byte(value))
		if err != nil {
			return err
		}
	}
	expires := t.ExpiresAt
	if edits.Expiry != nil {
		expires = *edits.Expiry
		if expires <= time.Now().UnixMilli() || expires > t.ExpiresAt {
			return fault.Conflict
		}
	}
	delay := t.MaxDelay
	if edits.Delay != nil {
		delay = *edits.Delay
		if delay <= 0 || delay > t.MaxDelay {
			return fault.Conflict
		}
	}
	if t.Kind == "scheduled" {
		schedule, err := readSchedule(ctx, tx, owner, t.ID)
		if err != nil {
			return err
		}
		if edits.Schedule != nil {
			schedule = *edits.Schedule
			if err = schedule.validate(time.Now(), expires); err != nil {
				return err
			}
		}
		if schedule.First >= expires {
			return fault.Invalid
		}
		if err = putSchedule(ctx, tx, owner, t.ID, t.Intent, schedule, expires); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `UPDATE tasks SET instruction=COALESCE($3,instruction),expires_at=$4,max_delay_ms=$5 WHERE user_id=$1 AND id=$2`,
		owner, t.ID, instruction, time.UnixMilli(expires), delay)
	return err
}

func (s *Service) taskSubscription(ctx context.Context, tx pgx.Tx, owner, task, device, intent string) error {
	var revision int64
	var watch string
	if err := tx.QueryRow(ctx, `UPDATE devices SET listener_revision=listener_revision+1 WHERE id=$1 AND user_id=$2 AND (active OR $3<>'active')
    RETURNING listener_revision`, device, owner, intent).Scan(&revision); err != nil {
		return notFound(err)
	}
	next := "blocked"
	switch intent {
	case "active":
		next = "pending_config"
	case "canceled":
		next = "retired"
	}
	err := tx.QueryRow(ctx, `UPDATE subscriptions SET generation=generation+1,state=$3,active_from_revision=$4
    WHERE task_id=$1 AND user_id=$2 AND state<>'retired' RETURNING watch_id::text`, task, owner, next, revision).Scan(&watch)
	if err != nil {
		return notFound(err)
	}
	if intent == "canceled" {
		if _, err = tx.Exec(ctx, `UPDATE watches SET active=false,state='stopped' WHERE id=$1
          AND NOT EXISTS(SELECT 1 FROM subscriptions WHERE watch_id=$1 AND state<>'retired')`, watch); err != nil {
			return err
		}
	}
	if intent == "active" {
		if _, err = tx.Exec(ctx, `UPDATE watches SET active=true,state='blocked',evaluation_revision=$2,effective_from=now() WHERE id=$1`, watch, revision); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE subscriptions s SET state='pending_config' FROM tasks t WHERE t.id=s.task_id AND s.watch_id=$1
     AND s.state='active' AND t.intent_state='active'`, watch); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE event_dispatches SET state='skipped',updated_at=now() WHERE subscription_id=(SELECT id FROM subscriptions WHERE task_id=$1)
       AND state='pending'`, task); err != nil {
		return err
	}
	_, err = s.writeConfig(ctx, tx, owner, device, revision)
	return err
}

type RetryTask struct {
	Version int64  `json:"expected_version"`
	Mode    string `json:"mode"`
	Key     string `json:"idempotency_key"`
}

func (s *Service) RetryTask(ctx context.Context, p Session, task, occurrence string, in RetryTask) (Object, error) {
	if !isID(task) || !isID(occurrence) || !isID(in.Key) || in.Version < 1 || (in.Mode != "publish" && in.Mode != "compute") {
		return nil, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Object, error) {
		epoch, err := s.auth.CheckUserTx(ctx, tx, p)
		if err != nil {
			return nil, err
		}
		scope := "retry:" + occurrence
		if out, ok, err := commandReplay(ctx, tx, p.UserID, scope, in.Key, in); ok || err != nil {
			return out, err
		}
		var version int64
		var run, taskKind, goal, occState, intent, conv string
		var device, active *string
		var deadline, expires time.Time
		err = tx.QueryRow(ctx, `SELECT t.version,o.run_id::text,t.kind,t.goal_kind,o.state,t.intent_state,t.conversation_id::text,
   t.origin_device_id::text,t.active_run_id::text,o.deadline,t.expires_at FROM task_occurrences o JOIN tasks t ON t.id=o.task_id
   WHERE o.user_id=$1 AND o.task_id=$2 AND o.id=$3 FOR UPDATE OF t,o`, p.UserID, task, occurrence).
			Scan(&version, &run, &taskKind, &goal, &occState, &intent, &conv, &device, &active, &deadline, &expires)
		if err != nil {
			return nil, notFound(err)
		}
		if version != in.Version || intent != "active" || taskKind == "proactive_topic" {
			return nil, fault.Conflict
		}
		if in.Mode == "publish" {
			// Retain the original execution identity and guard against replay of an unresolved external write.
			var until time.Time
			err = tx.QueryRow(ctx, `UPDATE prepared_outputs p SET state='pending' FROM conversation_runs cr,conversations c
     WHERE p.run_id=$1 AND p.user_id=$2 AND p.state='failed' AND p.body IS NOT NULL AND p.deadline>now()
     AND cr.run_id=p.run_id AND c.id=cr.conversation_id
     AND NOT EXISTS(SELECT 1 FROM tool_operations o WHERE o.run_id=p.run_id AND(o.state='unknown' OR o.disputed))
     AND NOT EXISTS(SELECT 1 FROM messages m WHERE m.source_run_id=p.run_id AND m.role='assistant')
     RETURNING p.deadline`, run, p.UserID).Scan(&until)
			if errors.Is(err, pgx.ErrNoRows) && goal == "action" && occState == "succeeded" {
				var verified bool
				// A successful device result may still have a queued or running reply.
				err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM tool_operations o JOIN conversation_runs cr ON cr.run_id=o.run_id
                  JOIN runs r ON r.id=o.run_id AND r.state IN ('succeeded','failed','canceled')
                  JOIN messages m ON m.id=cr.input_message_id WHERE o.run_id=$1 AND o.user_id=$2 AND o.state='succeeded'
                  AND NOT o.disputed AND m.body IS NOT NULL AND NOT EXISTS(SELECT 1 FROM prepared_outputs WHERE run_id=$1))`, run, p.UserID).Scan(&verified)
				if err != nil {
					return nil, err
				}
				if !verified {
					return nil, fault.Conflict
				}
				until = time.Now().Add(time.Hour)
				cipher, err := s.seal(p.UserID, conv, "prepared:"+run, []byte("已确认日历日程创建成功。"))
				if err != nil {
					return nil, err
				}
				if _, err = tx.Exec(ctx, `INSERT INTO prepared_outputs(run_id,user_id,body,state,deadline) VALUES($1,$2,$3,'pending',$4)`,
					run, p.UserID, cipher, until); err != nil {
					return nil, err
				}
			}
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, fault.Conflict
			}
			if err != nil {
				return nil, err
			}
			if goal == "action" {
				// Publication reuses a verified original result after maintenance
				// advanced Task.version. It grants no new execution permission.
				tag, err := tx.Exec(ctx, `UPDATE conversation_runs cr SET task_version=$3 FROM tasks t,task_occurrences oc,tool_operations op,messages source
                  WHERE cr.user_id=$1 AND cr.run_id=$2 AND t.user_id=$1 AND t.id=$4 AND t.version=$3 AND t.intent_state='active' AND t.lifecycle_state='completed'
                  AND (t.active_run_id IS NULL OR t.active_run_id=cr.run_id)
                  AND oc.user_id=$1 AND oc.task_id=t.id AND oc.id=$5 AND oc.id=cr.occurrence_id AND oc.run_id=cr.run_id AND oc.state='succeeded'
                  AND oc.id=(SELECT latest.id FROM task_occurrences latest WHERE latest.task_id=t.id ORDER BY latest.created_at DESC,latest.id DESC LIMIT 1)
                  AND op.id=oc.operation_id AND op.user_id=$1 AND op.run_id=oc.run_id AND op.state='succeeded' AND NOT op.disputed AND op.result_provenance IN ('provider_verified','user_confirmed')
                  AND source.id=cr.input_message_id AND source.user_id=$1 AND source.conversation_id=cr.conversation_id AND source.body IS NOT NULL`, p.UserID, run, version, task, occurrence)
				if err != nil {
					return nil, err
				}
				if tag.RowsAffected() != 1 {
					return nil, fault.Conflict
				}
			}
			if goal == "notify" {
				tag, err := tx.Exec(ctx, `UPDATE tasks t SET active_run_id=$2 FROM conversation_runs cr,task_occurrences o
				    WHERE t.user_id=$1 AND t.id=$3 AND t.expires_at>now() AND t.lifecycle_state='open'
				      AND (t.kind<>'event' OR EXISTS(SELECT 1 FROM devices d WHERE d.id=t.origin_device_id AND d.user_id=t.user_id AND d.active))
				      AND (t.active_run_id IS NULL OR t.active_run_id=$2)
				      AND cr.run_id=$2 AND cr.user_id=t.user_id AND cr.task_version=t.version
				      AND o.id=$4 AND o.id=cr.occurrence_id AND o.task_id=t.id
				      AND o.id=(SELECT latest.id FROM task_occurrences latest WHERE latest.task_id=t.id ORDER BY latest.created_at DESC,latest.id DESC LIMIT 1)`,
					p.UserID, run, task, occurrence)
				if err != nil {
					return nil, err
				}
				if tag.RowsAffected() != 1 {
					return nil, fault.Conflict
				}
				if _, err = tx.Exec(ctx, `UPDATE task_occurrences SET state='running' WHERE id=$1 AND state='failed'`, occurrence); err != nil {
					return nil, err
				}
			}
			if err = job(ctx, tx, p.UserID, "publish", "publish-retry:"+run+":"+in.Key, Object{"run_id": run, "retry": true}, until); err != nil {
				return nil, err
			}
		} else {
			if (taskKind != "event" && taskKind != "scheduled") || goal != "notify" || occState != "failed" ||
				active != nil || !deadline.After(time.Now()) || !expires.After(time.Now()) {
				return nil, fault.Conflict
			}
			var origin string
			if taskKind == "event" {
				if device == nil {
					return nil, fault.Conflict
				}
				origin = *device
			}
			var current bool
			err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversation_runs cr
			    WHERE cr.user_id=$1 AND cr.run_id=$2 AND cr.task_version=$3
			      AND NOT EXISTS(SELECT 1 FROM prepared_outputs p WHERE p.run_id=cr.run_id AND p.state='suppressed')
			      AND cr.occurrence_id=(SELECT id FROM task_occurrences WHERE task_id=$4 ORDER BY created_at DESC,id DESC LIMIT 1))`,
				p.UserID, run, version, task).Scan(&current)
			if err != nil {
				return nil, err
			}
			if !current {
				return nil, fault.Conflict
			}
			run, err = s.startReminderRun(ctx, tx, p.UserID, epoch, task, conv, origin, occurrence, version, deadline)
			if err != nil {
				return nil, err
			}
		}
		out := Object{"id": occurrence, "version": version}
		kind := "publication_retried"
		if in.Mode == "compute" {
			kind = "attempt_started"
		}
		if err = appendRunTaskEvent(ctx, tx, p.UserID, run, taskEvent{Key: "retry:" + in.Key, Kind: kind, Reason: "user_request"}); err != nil {
			return nil, err
		}
		return out, saveCommand(ctx, tx, p.UserID, scope, in.Key, in, out)
	})
}
