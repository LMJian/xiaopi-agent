package product

import (
	"bytes"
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

const mainSystemInstruction = "You are a personal assistant. Reply in the user's language. Call calendar_create for an explicit calendar request or to continue its pending draft. Pass only fields supplied in the current user message. Use the tool result to ask only for missing or invalid fields. Present the native approval as the step that confirms the final event. Use condition_reminder for explicit scheduled or condition reminders, including training or sleep completion. Clarify only the missing time, condition, time zone or recurrence; leave confirmation to the native approval. Do not claim that a tool, device action, delivery, or scheduled task happened without a trusted result."

func (s *Service) Main(ctx context.Context, l jobs.Lease) ([]byte, error) {
	ctx = jobs.WithObservation(ctx, l)
	if s.model == nil {
		return nil, ErrModelUnavailable
	}
	var conversation, mid string
	var inputSeq int64
	var draftPending bool
	err := s.pool.QueryRow(ctx, `SELECT cr.conversation_id::text,m.id::text,m.seq,
        EXISTS(SELECT 1 FROM calendar_drafts d WHERE d.user_id=cr.user_id AND d.conversation_id=cr.conversation_id AND d.expires_at>now())
        FROM conversation_runs cr
        JOIN messages m ON m.id=cr.input_message_id AND m.user_id=cr.user_id
        WHERE cr.run_id=$1 AND cr.user_id=$2 AND m.body IS NOT NULL`, l.RunID, l.UserID).Scan(&conversation, &mid, &inputSeq, &draftPending)
	if err != nil {
		return nil, notFound(err)
	}
	var messages []*schema.Message
	var currentInput string
	var inputCreated time.Time
	mode, _, _, err := s.continuationInput(ctx, l)
	if err != nil {
		return nil, err
	}
	calendar := &calendarTool{s: s, lease: l}
	mainTools := []tool.BaseTool{calendar, &memoryTool{s: s, lease: l}, &reminderTool{s: s, lease: l}}
	if mode == "review" {
		mainTools = nil
	} else if mode == "revise" {
		mainTools = []tool.BaseTool{calendar}
	}
	messages, currentInput, inputCreated, err = s.mainContext(ctx, l, conversation, mid, inputSeq, mainTools)
	if err != nil {
		return nil, err
	}
	if draftPending && mode == "" {
		messages[0].Content += " This conversation has a pending calendar draft. Set mode to continue if this message supplies details for it."
	}
	if mode != "" {
		reference, err := s.continuationReference(ctx, l)
		if err != nil {
			return nil, err
		}
		messages = append(messages[:len(messages)-1], schema.UserMessage(reference), messages[len(messages)-1])
		if mode == "review" {
			messages[0].Content += " This turn is a read-only task review. Explain current reference facts. Do not propose an operation, call a tool, or claim to execute anything."
		}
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
	calendar.wait, calendar.input, calendar.inputCreated = wait, currentInput, inputCreated
	if len(mainTools) == 3 {
		mainTools[2].(*reminderTool).wait = wait
	}
	sdk, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Name: "personal_main", Description: "Answers the personal conversation and proposes calendar actions with approval",
		Model: budgeted, MaxIterations: 3,
		ToolsConfig: adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: mainTools}},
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
	return s.prepareReply(ctx, l, conversation, mid, answer, wait)
}

func (s *Service) prepareReply(ctx context.Context, l jobs.Lease, conversation, mid, answer, wait string) ([]byte, error) {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	encrypted, err := s.seal(l.UserID, conversation, "prepared:"+l.RunID, []byte(answer))
	if err != nil {
		return nil, err
	}
	err = s.runtime.FinishWith(stopCtx, l, nil, nil, func(tx pgx.Tx) error {
		if l.Profile == digestProfile {
			if err := checkDigestRun(stopCtx, tx, l.UserID, l.RunID); err != nil {
				return err
			}
		} else {
			var current bool
			if e := tx.QueryRow(stopCtx, `SELECT cr.memory_epoch=u.memory_epoch FROM conversation_runs cr JOIN user_control u ON u.user_id=cr.user_id WHERE cr.run_id=$1`, l.RunID).Scan(&current); e != nil {
				return e
			}
			if !current {
				return fault.Conflict
			}

		}
		var inputVisible bool
		e := tx.QueryRow(stopCtx, `SELECT body IS NOT NULL FROM messages WHERE id=$1 AND user_id=$2 AND conversation_id=$3`, mid, l.UserID, conversation).Scan(&inputVisible)
		if e != nil {
			return notFound(e)
		}
		if !inputVisible {
			return agent.ErrStale
		}
		if wait != "" {
			_, e = tx.Exec(stopCtx, `UPDATE run_waits SET state='canceled' WHERE id=$1 AND state IN ('preparing','ready')`, wait)
			if e != nil {
				return e
			}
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
	observed := l
	observed.RunID = args.Run
	ctx = jobs.WithObservation(ctx, observed)
	publication := ""
	messageID := ""
	output, err := withTx(ctx, s.pool, func(tx pgx.Tx) ([]byte, error) {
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
		var isDigest bool
		var input *string
		var body []byte
		var deadline time.Time
		err = tx.QueryRow(ctx, `SELECT o.state,cr.conversation_id::text,cr.input_message_id::text,o.body,o.deadline,cr.digest_session_hash IS NOT NULL
            FROM prepared_outputs o JOIN conversation_runs cr ON cr.run_id=o.run_id
            WHERE o.user_id=$1 AND o.run_id=$2 FOR UPDATE OF o`, l.UserID, args.Run).Scan(&state, &conv, &input, &body, &deadline, &isDigest)
		if err != nil {
			return nil, notFound(err)
		}
		if state != "pending" {
			return nil, nil
		}
		goalAllowed, err := s.goalPublication(ctx, tx, l.UserID, args.Run)
		if err != nil {
			return nil, err
		}
		if isDigest {
			if err = checkDigestRun(ctx, tx, l.UserID, args.Run); err != nil {
				if !errors.Is(err, fault.Conflict) {
					return nil, err
				}
				goalAllowed = false
			}
		}
		if !goalAllowed {
			publication = "suppressed"
			_, err = tx.Exec(ctx, `UPDATE prepared_outputs SET state='suppressed',body=NULL WHERE run_id=$1 AND state='pending'`, args.Run)
			return nil, err
		}
		if body == nil || !deadline.After(time.Now()) {
			_, err = tx.Exec(ctx, `UPDATE prepared_outputs SET state='failed',body=NULL WHERE run_id=$1`, args.Run)
			return nil, err
		}
		var allowed bool
		err = tx.QueryRow(ctx, `SELECT NOT EXISTS(
            SELECT 1 FROM messages input WHERE input.id=cr.input_message_id AND input.reply_to IS NOT NULL
            AND NOT EXISTS(SELECT 1 FROM messages WHERE id=input.reply_to AND user_id=cr.user_id
                AND conversation_id=cr.conversation_id AND `+visibleSuggestion+`))
            AND (cr.target_task_id IS NULL OR EXISTS(SELECT 1 FROM tasks target WHERE target.id=cr.target_task_id AND target.user_id=cr.user_id AND target.conversation_id=cr.conversation_id AND target.version=cr.task_version)) AND (cr.occurrence_id IS NULL OR EXISTS(
            SELECT 1 FROM task_occurrences o JOIN tasks t ON t.id=o.task_id WHERE o.id=cr.occurrence_id AND
            t.version=cr.task_version AND t.intent_state='active'
              AND NOT EXISTS(SELECT 1 FROM tool_operations tool WHERE tool.run_id=cr.run_id AND tool.disputed)
              AND (t.kind<>'event' OR EXISTS(SELECT 1 FROM devices d WHERE d.id=t.origin_device_id AND d.active))
              AND
              ((t.active_run_id=cr.run_id AND t.expires_at>now()) OR
               ($3 AND (t.active_run_id IS NULL OR t.active_run_id=cr.run_id)
                   AND t.goal_kind='action' AND o.state='succeeded' AND t.lifecycle_state='completed'))
        )) FROM conversation_runs cr WHERE cr.run_id=$1 AND cr.user_id=$2`, args.Run, l.UserID, args.Retry).Scan(&allowed)
		if err != nil {
			return nil, err
		}
		var candidate *string
		var candidateAllowed bool
		var evidenceDigest []byte
		var candidateTask *string
		var scopes []string
		var zone, quietStart, quietEnd string
		err = tx.QueryRow(ctx, `SELECT ca.id::text,COALESCE(
            ca.state='reviewing' AND ca.deadline>now() AND ca.task_version=t.version AND ca.context_version=c.context_version
            AND ca.memory_epoch=u.memory_epoch AND (ts.last_publish IS NULL OR ts.last_publish+make_interval(secs=>ts.cooldown_seconds)<=now()), true),
            coalesce(ts.time_zone,''),coalesce(ts.quiet_start,''),coalesce(ts.quiet_end,''),ca.evidence_digest,ca.task_id::text,COALESCE(ts.data_scopes,ARRAY[]::text[])
           FROM conversation_runs cr JOIN conversations c ON c.id=cr.conversation_id JOIN user_control u ON u.user_id=cr.user_id
           LEFT JOIN candidates ca ON ca.run_id=cr.run_id LEFT JOIN tasks t ON t.id=ca.task_id
           LEFT JOIN topic_settings ts ON ts.task_id=t.id WHERE cr.run_id=$1`, args.Run).
			Scan(&candidate, &candidateAllowed, &zone, &quietStart, &quietEnd, &evidenceDigest, &candidateTask, &scopes)
		if err != nil {
			return nil, err
		}
		if candidate != nil {
			candidateAllowed = candidateAllowed && len(evidenceDigest) == 32
		}
		if allowed && candidate != nil && candidateAllowed && !quietNow(time.Now(), zone, quietStart, quietEnd) {
			evidence, err := s.selectTopicEvidence(ctx, tx, l.UserID, scopes)
			if err != nil {
				return nil, err
			}
			candidateAllowed = bytes.Equal(evidence.digest, evidenceDigest)
			if candidateAllowed {
				tag, err := tx.Exec(ctx, `INSERT INTO proactive_evidence_publications(user_id,task_id,evidence_digest,expires_at) VALUES($1,$2,$3,now()+interval '30 days') ON CONFLICT(user_id,task_id,evidence_digest) DO UPDATE SET expires_at=EXCLUDED.expires_at WHERE proactive_evidence_publications.expires_at<=now()`, l.UserID, *candidateTask, evidenceDigest)
				if err != nil {
					return nil, err
				}
				candidateAllowed = tag.RowsAffected() == 1
			}
		}
		if !allowed || (candidate != nil && (!candidateAllowed || quietNow(time.Now(), zone, quietStart, quietEnd))) {
			if candidate != nil {
				if _, err = tx.Exec(ctx, `UPDATE candidates SET state='suppressed',proposal=NULL WHERE id=$1 AND state IN ('pending_review','reviewing','deferred')`, *candidate); err != nil {
					return nil, err
				}
			}
			if candidate != nil {
				if _, err = tx.Exec(ctx, `UPDATE tasks SET active_run_id=NULL WHERE user_id=$1 AND active_run_id=$2`, l.UserID, args.Run); err != nil {
					return nil, err
				}
				if _, err = tx.Exec(ctx, `UPDATE task_occurrences SET state='succeeded' WHERE user_id=$1 AND run_id=$2 AND state='running'`, l.UserID, args.Run); err != nil {
					return nil, err
				}
			}
			publication = "suppressed"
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
		_, err = tx.Exec(ctx, `WITH target AS (
            SELECT t.id, (t.goal_kind='notify' AND
                NOT EXISTS(SELECT 1 FROM task_schedules q WHERE q.task_id=t.id AND q.recurrence<>'once') AND
                NOT EXISTS(SELECT 1 FROM subscriptions sub JOIN watches w ON w.id=sub.watch_id WHERE sub.task_id=t.id
                  AND w.rule->'emit'->>'on_new_subscription'='future_only')) AS finish
              FROM tasks t WHERE t.active_run_id=$1 AND t.user_id=$2
            ) UPDATE tasks t SET lifecycle_state=CASE WHEN target.finish THEN 'completed' ELSE t.lifecycle_state END,
              active_run_id=NULL,version=t.version+CASE WHEN target.finish OR t.goal_kind<>'notify' THEN 1 ELSE 0 END
              FROM target WHERE t.id=target.id`, args.Run, l.UserID)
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
		if err = stampTaskProgress(ctx, tx, l.UserID, "", args.Run); err != nil {
			return nil, err
		}
		if err = stampReviewFact(ctx, tx, l.UserID, mid); err != nil {
			return nil, err
		}
		if err = s.reportGoalWindow(ctx, tx, l.UserID, args.Run, mid); err != nil {
			return nil, err
		}
		if candidate != nil {
			if _, err = tx.Exec(ctx, `UPDATE candidates SET state='published',message_id=$2 WHERE id=$1`, *candidate, mid); err != nil {
				return nil, err
			}
			if _, err = tx.Exec(ctx, `UPDATE topic_settings SET last_publish=now() WHERE task_id=(SELECT task_id FROM candidates WHERE id=$1)`, *candidate); err != nil {
				return nil, err
			}
		}
		if err = appendRunTaskEvent(ctx, tx, l.UserID, args.Run, taskEvent{Key: "message:" + mid + ":1", Kind: "message_committed", Message: mid}); err != nil {
			return nil, err
		}
		if !isDigest {
			if err = queueNotifications(ctx, tx, l.UserID, mid); err != nil {
				return nil, err
			}
		}
		publication = "committed"
		messageID = mid
		err = runEvent(ctx, tx, l.UserID, conv, args.Run, "committed", 0)
		return nil, err
	})
	if err == nil && publication != "" {
		jobs.Observe(ctx, "publication_"+publication, "message_id", messageID)
	}
	return output, err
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
