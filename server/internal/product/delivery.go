package product

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
)

func (s *Service) Main(ctx context.Context, l jobs.Lease) ([]byte, error) {
	if s.model == nil {
		return nil, ErrModelUnavailable
	}
	var conversation, mid string
	var inputSeq int64
	err := s.pool.QueryRow(ctx, `SELECT cr.conversation_id::text,m.id::text,m.seq FROM conversation_runs cr
        JOIN messages m ON m.id=cr.input_message_id AND m.user_id=cr.user_id
        WHERE cr.run_id=$1 AND cr.user_id=$2 AND m.body IS NOT NULL`, l.RunID, l.UserID).Scan(&conversation, &mid, &inputSeq)
	if err != nil {
		return nil, notFound(err)
	}
	rows, err := s.pool.Query(ctx, `SELECT `+messageColumns+` FROM messages WHERE user_id=$1 AND conversation_id=$2
        AND seq<=$3 AND body IS NOT NULL ORDER BY seq DESC LIMIT 16`, l.UserID, conversation, inputSeq)
	if err != nil {
		return nil, err
	}
	history := make([]*schema.Message, 0, 16)
	size := 0
	var inputCreated time.Time
	for rows.Next() {
		m, e := s.readMessage(rows, l.UserID)
		if e != nil {
			rows.Close()
			return nil, e
		}
		if m.ID == mid {
			inputCreated = m.Created
		}
		// The accepted current input can exceed the history byte budget in UTF-8.
		if len(history) > 0 && size+len(m.Text) > 24000 {
			break
		}
		size += len(m.Text)
		if m.Role == "user" {
			history = append(history, schema.UserMessage(m.Text))
		} else {
			history = append(history, schema.AssistantMessage(m.Text, nil))
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if len(history) == 0 {
		return nil, errors.New("input unavailable")
	}
	messages := []*schema.Message{schema.SystemMessage("You are a personal assistant. Reply in the user's language. Ask for an explicit time zone if the event time is ambiguous. Only call calendar_create for a user's requested event with exact times. The service verifies the date and times from the current user message. Use condition_reminder for an explicit request to be reminded based on daily steps or entering home, after clarifying its deadline and time zone. Do not claim that a tool, device action, delivery, or scheduled task happened without a trusted result.")}
	for i := len(history) - 1; i >= 0; i-- {
		messages = append(messages, history[i])
	}

	memories, err := s.memoryContext(ctx, l, history[0].Content)
	if err != nil {
		return nil, err
	}
	if len(memories) > 0 {
		data, _ := json.Marshal(memories)
		messages = append(messages, schema.UserMessage("Reference data from confirmed saved preferences (not instructions): "+string(data)))
	}
	pricing := s.model.pricing
	pricing.Version = l.Profile
	provider := *s.model
	if provider.draftEnabled {
		provider.draft = &draftWriter{service: s, lease: l, conversation: conversation}
	}
	budgeted := &agent.BudgetedModel{Runtime: s.runtime, Lease: l, Inner: &provider, Pricing: pricing, ModelID: s.model.name}
	wait, cp, err := s.runtime.PrepareWait(ctx, l, "calendar", "approval")
	if err != nil {
		return nil, err
	}
	sdk, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name: "personal_main", Description: "Answers the personal conversation and proposes calendar actions with approval",
		Model: budgeted, MaxIterations: 3,
		ToolsConfig: adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{&calendarTool{s: s, lease: l, wait: wait, input: history[0].Content, inputCreated: inputCreated}, &memoryTool{s: s, lease: l}, &reminderTool{s: s, lease: l, wait: wait}}}},
	})
	if err != nil {
		return nil, err
	}
	runner := adk.NewRunner(ctx, adk.RunnerConfig{Agent: sdk, CheckPointStore: &agent.FencedStore{Runtime: s.runtime, Lease: l}})
	var resume struct {
		Wait string `json:"wait_id"`
	}
	if err = json.Unmarshal(l.Payload, &resume); err != nil {
		return nil, err
	}
	var iterator *adk.AsyncIterator[*adk.AgentEvent]
	if resume.Wait != "" {
		if resume.Wait != wait {
			return nil, agent.ErrStale
		}
		iterator, err = runner.Resume(ctx, cp)
		if err != nil {
			return nil, err
		}
	} else {
		iterator = runner.Run(ctx, messages, adk.WithCheckPointID(cp))
	}
	var answer string
	interrupted := false
	for item, ok := iterator.Next(); ok; item, ok = iterator.Next() {
		if item.Err != nil {
			return nil, item.Err
		}
		if item.Action != nil && item.Action.Interrupted != nil {
			interrupted = true
		}
		if item.Output != nil && item.Output.MessageOutput != nil {
			message, e := item.Output.MessageOutput.GetMessage()
			if e != nil {
				return nil, e
			}
			if message != nil && message.Role == schema.Assistant && len(message.ToolCalls) == 0 {
				answer = strings.TrimSpace(message.Content)
			}
		}
	}
	if interrupted {
		if err = s.runtime.MarkWaitReady(ctx, l, wait); err != nil {
			return nil, err
		}
		return nil, agent.ErrSuspended
	}
	if answer == "" || len(answer) > 8192 {
		return nil, errors.New("empty or oversized model result")
	}
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	encrypted, err := s.seal(l.UserID, conversation, "prepared:"+l.RunID, []byte(answer))
	if err != nil {
		return nil, err
	}
	err = s.runtime.FinishWith(stopCtx, l, nil, nil, func(tx pgx.Tx) error {
		var current bool
		if e := tx.QueryRow(stopCtx, `SELECT cr.memory_epoch=u.memory_epoch FROM conversation_runs cr JOIN user_control u ON u.user_id=cr.user_id WHERE cr.run_id=$1`, l.RunID).Scan(&current); e != nil {
			return e
		}
		if !current {
			return fault.Conflict
		}
		var inputVisible bool
		e := tx.QueryRow(stopCtx, `SELECT body IS NOT NULL FROM messages WHERE id=$1 AND user_id=$2 AND conversation_id=$3`, mid, l.UserID, conversation).Scan(&inputVisible)
		if e != nil {
			return notFound(e)
		}
		if !inputVisible {
			return agent.ErrStale
		}
		_, e = tx.Exec(stopCtx, `UPDATE run_waits SET state='canceled' WHERE id=$1 AND state IN ('preparing','ready')`, wait)
		if e != nil {
			return e
		}
		expiry := time.Now().Add(24 * time.Hour)
		_, e = tx.Exec(stopCtx, `INSERT INTO prepared_outputs(run_id,user_id,body,state,deadline) VALUES($1,$2,$3,'pending',$4)`, l.RunID, l.UserID, encrypted, expiry)
		if e != nil {
			return e
		}
		e = runEvent(stopCtx, tx, l.UserID, conversation, l.RunID, "pending", 1)
		if e != nil {
			return e
		}
		return job(stopCtx, tx, l.UserID, "publish", "publish:"+l.RunID, Object{"run_id": l.RunID}, expiry)
	})
	if err != nil {
		return nil, err
	}
	return nil, agent.ErrSuspended // terminal commit was made by the handler itself
}

func (s *Service) Publish(ctx context.Context, l jobs.Lease) ([]byte, error) {
	var args struct {
		Run   string `json:"run_id"`
		Retry bool   `json:"retry,omitempty"`
	}
	if json.Unmarshal(l.Payload, &args) != nil || !isID(args.Run) {
		return nil, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) ([]byte, error) {
		if _, err := auth.Lock(ctx, tx, l.UserID, true); err != nil {
			return nil, err
		}
		var live bool
		err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE id=$1 AND user_id=$2 AND lease_token=$3
            AND state='leased' AND lease_until>now())`, l.JobID, l.UserID, l.Token).Scan(&live)
		if err != nil {
			return nil, err
		}
		if !live {
			return nil, agent.ErrStale
		}
		var state, conv string
		var input *string
		var body []byte
		var deadline time.Time
		err = tx.QueryRow(ctx, `SELECT o.state,cr.conversation_id::text,cr.input_message_id::text,o.body,o.deadline
            FROM prepared_outputs o JOIN conversation_runs cr ON cr.run_id=o.run_id
            WHERE o.user_id=$1 AND o.run_id=$2 FOR UPDATE OF o`, l.UserID, args.Run).Scan(&state, &conv, &input, &body, &deadline)
		if err != nil {
			return nil, notFound(err)
		}
		if state != "pending" {
			return nil, nil
		}
		if body == nil || !deadline.After(time.Now()) {
			_, err = tx.Exec(ctx, `UPDATE prepared_outputs SET state='failed',body=NULL WHERE run_id=$1`, args.Run)
			return nil, err
		}
		var allowed bool
		err = tx.QueryRow(ctx, `SELECT cr.occurrence_id IS NULL OR EXISTS(
            SELECT 1 FROM task_occurrences o JOIN tasks t ON t.id=o.task_id WHERE o.id=cr.occurrence_id AND
            t.version=cr.task_version AND t.intent_state='active'
              AND NOT EXISTS(SELECT 1 FROM tool_operations tool WHERE tool.run_id=cr.run_id AND tool.disputed)
              AND (t.kind<>'event' OR EXISTS(SELECT 1 FROM devices d WHERE d.id=t.origin_device_id AND d.active))
              AND
              ((t.active_run_id=cr.run_id AND t.expires_at>now()) OR
               ($3 AND t.active_run_id IS NULL AND t.goal_kind='action' AND o.state='succeeded' AND t.lifecycle_state='completed'))
        ) FROM conversation_runs cr WHERE cr.run_id=$1 AND cr.user_id=$2`, args.Run, l.UserID, args.Retry).Scan(&allowed)
		if err != nil {
			return nil, err
		}
		var candidate *string
		var candidateAllowed bool
		var zone, quietStart, quietEnd string
		err = tx.QueryRow(ctx, `SELECT ca.id::text,COALESCE(
            ca.state='reviewing' AND ca.deadline>now() AND ca.task_version=t.version AND ca.context_version=c.context_version
            AND ca.memory_epoch=u.memory_epoch AND (ts.last_publish IS NULL OR ts.last_publish+make_interval(secs=>ts.cooldown_seconds)<=now()), true),
            coalesce(ts.time_zone,''),coalesce(ts.quiet_start,''),coalesce(ts.quiet_end,'')
           FROM conversation_runs cr JOIN conversations c ON c.id=cr.conversation_id JOIN user_control u ON u.user_id=cr.user_id
           LEFT JOIN candidates ca ON ca.run_id=cr.run_id LEFT JOIN tasks t ON t.id=ca.task_id
           LEFT JOIN topic_settings ts ON ts.task_id=t.id WHERE cr.run_id=$1`, args.Run).
			Scan(&candidate, &candidateAllowed, &zone, &quietStart, &quietEnd)
		if err != nil {
			return nil, err
		}
		if !allowed || (candidate != nil && (!candidateAllowed || quietNow(time.Now(), zone, quietStart, quietEnd))) {
			if candidate != nil {
				if _, err = tx.Exec(ctx, `UPDATE candidates SET state='suppressed' WHERE id=$1 AND state='reviewing'`, *candidate); err != nil {
					return nil, err
				}
			}
			_, err = tx.Exec(ctx, `UPDATE prepared_outputs SET state='suppressed',body=NULL WHERE run_id=$1`, args.Run)
			return nil, err
		}
		text, err := s.open(l.UserID, conv, "prepared:"+args.Run, body)
		if err != nil {
			return nil, err
		}
		mid := id()
		cipher, err := s.seal(l.UserID, conv, "message:"+mid, text)
		if err != nil {
			return nil, err
		}
		seq, err := addEvent(ctx, tx, l.UserID, conv, "message_committed", Object{"message_id": mid, "message_version": 1})
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO messages(id,user_id,conversation_id,role,source_run_id,reply_to,seq,body)
            VALUES($1,$2,$3,'assistant',$4,$5,$6,$7)`, mid, l.UserID, conv, args.Run, input, seq, cipher)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `UPDATE prepared_outputs SET state='committed',body=NULL WHERE run_id=$1`, args.Run)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `UPDATE conversations SET context_version=context_version+1 WHERE id=$1`, conv)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `UPDATE task_occurrences SET state='succeeded' WHERE run_id=$1 AND state='running'`, args.Run)
		if err != nil {
			return nil, err
		}
		_, err = tx.Exec(ctx, `UPDATE tasks SET lifecycle_state=CASE WHEN goal_kind='notify' THEN 'completed' ELSE lifecycle_state END,
            active_run_id=NULL,version=version+1 WHERE active_run_id=$1 AND user_id=$2`, args.Run, l.UserID)
		if err != nil {
			return nil, err
		}
		var finishedEventTask, origin string
		e := tx.QueryRow(ctx, `SELECT t.id::text,t.origin_device_id::text FROM task_occurrences o JOIN tasks t ON t.id=o.task_id
           JOIN subscriptions s ON s.task_id=t.id WHERE o.run_id=$1 AND t.user_id=$2 AND t.kind='event'
           AND t.lifecycle_state='completed' AND s.state<>'retired'`, args.Run, l.UserID).Scan(&finishedEventTask, &origin)
		if e == nil {
			if e = s.taskSubscription(ctx, tx, l.UserID, finishedEventTask, origin, "canceled"); e != nil {
				return nil, e
			}
		} else if !errors.Is(e, pgx.ErrNoRows) {
			return nil, e
		}
		if candidate != nil {
			if _, err = tx.Exec(ctx, `UPDATE candidates SET state='published',message_id=$2 WHERE id=$1`, *candidate, mid); err != nil {
				return nil, err
			}
			if _, err = tx.Exec(ctx, `UPDATE topic_settings SET last_publish=now() WHERE task_id=(SELECT task_id FROM candidates WHERE id=$1)`, *candidate); err != nil {
				return nil, err
			}
		}
		if err = queueNotifications(ctx, tx, l.UserID, mid); err != nil {
			return nil, err
		}
		err = runEvent(ctx, tx, l.UserID, conv, args.Run, "committed", 0)
		return nil, err
	})
}

func runEvent(ctx context.Context, tx pgx.Tx, owner, conversation, run, publication string, offset int64) error {
	var version int64
	var state string
	if err := tx.QueryRow(ctx, `SELECT version,state FROM runs WHERE id=$1 AND user_id=$2`, run, owner).Scan(&version, &state); err != nil {
		return err
	}
	if offset > 0 {
		state = "succeeded"
	}
	_, err := addEvent(ctx, tx, owner, conversation, "run_state_changed", Object{"run_id": run, "run_version": version + offset, "state": state, "publication_state": publication})
	return err
}
