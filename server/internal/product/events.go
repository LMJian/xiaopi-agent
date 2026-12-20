package product

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
)

const eventProfile = "event-v1"

type DeviceEvent struct {
	ID       string `json:"event_id"`
	Watch    string `json:"watch_instance_id"`
	Revision int64  `json:"config_revision"`
	At       int64  `json:"occurred_at_ms"`
	Window   string `json:"window_key"`
	Data     Object `json:"data"`
}

func (s *Service) Ingest(ctx context.Context, p Session, batch []DeviceEvent) ([]Object, error) {
	if len(batch) == 0 || len(batch) > 32 {
		return nil, fault.Invalid
	}
	items := make([]Object, 0, len(batch))
	for _, in := range batch {
		receipt, err := s.ingestOne(ctx, p, in)
		item := Object{"id": in.ID, "status": receipt.status, "retryable": false}
		if err != nil {
			status, code, _ := fault.Public(err)
			item["status"], item["code"], item["retryable"] = "rejected", code, status >= 500 || status == 429
			jobs.Observe(ctx, "device_event_rejected", "status", status, "code", code)
			if status == 401 {
				return nil, err
			}
		} else {
			item["matched_subscriptions"] = receipt.matched
			jobs.Observe(ctx, "device_event_received", "event_id", in.ID, "status", receipt.status, "matched_subscriptions", receipt.matched)
		}
		items = append(items, item)
	}
	return items, nil
}

type eventIngestReceipt struct {
	status  string
	matched int64
}

func (s *Service) ingestOne(ctx context.Context, p Session, in DeviceEvent) (eventIngestReceipt, error) {
	occurred := time.UnixMilli(in.At)
	if !isID(in.ID) || !isID(in.Watch) || in.Revision < 1 || (len(in.Window) != 10 && !isID(in.Window)) || len(in.Data) != 1 || in.Data["matched"] != true ||
		occurred.After(time.Now().Add(2*time.Minute)) || occurred.Before(time.Now().Add(-24*time.Hour)) {
		return eventIngestReceipt{}, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (eventIngestReceipt, error) {
		if err := s.checkDevice(ctx, tx, p); err != nil {
			return eventIngestReceipt{}, err
		}
		var prior []byte
		hash := digest(in)
		e := tx.QueryRow(ctx, `SELECT body_digest FROM events WHERE device_id=$1 AND id=$2 AND user_id=$3`, p.DeviceID, in.ID, p.UserID).Scan(&prior)
		if e == nil {
			if !bytes.Equal(prior, hash) {
				return eventIngestReceipt{}, fault.Conflict
			}
			var matched int64
			err := tx.QueryRow(ctx, `SELECT count(*) FROM event_dispatches WHERE device_id=$1 AND event_id=$2 AND user_id=$3`, p.DeviceID, in.ID, p.UserID).Scan(&matched)
			return eventIngestReceipt{status: "duplicate", matched: matched}, err
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return eventIngestReceipt{}, e
		}
		var raw []byte
		var evaluation int64
		var effective time.Time
		e = tx.QueryRow(ctx, `SELECT w.rule,w.evaluation_revision,w.effective_from FROM watches w WHERE w.id=$1 AND w.user_id=$2 AND w.device_id=$3 AND w.active
            AND EXISTS(SELECT 1 FROM listener_configs lc,jsonb_array_elements(lc.snapshot->'upserts') AS item
                WHERE lc.device_id=w.device_id AND lc.user_id=w.user_id AND lc.revision=$4 AND item->>'watch_instance_id'=w.id::text)`,
			in.Watch, p.UserID, p.DeviceID, in.Revision).Scan(&raw, &evaluation, &effective)
		if e != nil {
			return eventIngestReceipt{}, notFound(e)
		}
		if in.Revision < evaluation {
			return eventIngestReceipt{}, fault.Conflict
		}
		var rule Rule
		if e = json.Unmarshal(raw, &rule); e != nil {
			return eventIngestReceipt{}, e
		}
		zone, e := time.LoadLocation(rule.Window.Zone)
		if e != nil {
			return eventIngestReceipt{}, e
		}
		if rule.Emit.New == "future_only" && in.At < effective.UnixMilli() {
			return eventIngestReceipt{}, fault.Conflict
		}
		if (rule.Window.Kind == "completion" && (!isID(in.Window) || in.Window != strings.ToLower(in.Window))) ||
			(rule.Window.Kind == "local_day" && occurred.In(zone).Format("2006-01-02") != in.Window) {
			return eventIngestReceipt{}, fault.Invalid
		}
		_, e = tx.Exec(ctx, `INSERT INTO events(user_id,device_id,id,watch_id,config_revision,occurred_at,window_key,body_digest)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, p.UserID, p.DeviceID, in.ID, in.Watch, in.Revision, occurred, in.Window, hash)
		if e != nil {
			return eventIngestReceipt{}, e
		}
		dispatches, e := tx.Exec(ctx, `INSERT INTO event_dispatches(id,user_id,event_id,device_id,subscription_id,generation,task_version)
            SELECT gen_random_uuid(),s.user_id,$1,$2,s.id,s.generation,t.version FROM subscriptions s JOIN tasks t ON t.id=s.task_id
            WHERE s.user_id=$3 AND s.watch_id=$4 AND s.state IN ('active','pending_config') AND s.active_from_revision<=$5
            AND t.intent_state='active' AND t.lifecycle_state='open' AND t.expires_at>now()
            AND $6::timestamptz+t.max_delay_ms*interval '1 millisecond'>now()
            AND (NOT $7::boolean OR NOT EXISTS(SELECT 1 FROM event_dispatches prior JOIN events e
                ON e.device_id=prior.device_id AND e.id=prior.event_id WHERE prior.subscription_id=s.id
                AND prior.created_at>now()-interval '24 hours' AND prior.state IN ('pending','dispatched')
                AND (e.window_key=$8 OR ($9::boolean AND e.occurred_at > $6::timestamptz - interval '10 minutes'
                   AND e.occurred_at < $6::timestamptz + interval '10 minutes'))))`, in.ID, p.DeviceID, p.UserID, in.Watch, in.Revision, occurred,
			rule.Emit.New == "future_only", in.Window, rule.isDeparture())
		if e != nil {
			return eventIngestReceipt{}, e
		}
		if e = s.queueDispatches(ctx, tx, p.UserID, p.DeviceID, dispatchBatchSize); e != nil {
			return eventIngestReceipt{}, e
		}
		return eventIngestReceipt{status: "accepted", matched: dispatches.RowsAffected()}, nil
	})
}

const dispatchBatchSize = 128

func (s *Service) queueDispatches(ctx context.Context, tx pgx.Tx, owner, device string, limit int) error {
	_, err := tx.Exec(ctx, `INSERT INTO jobs(id,user_id,queue,kind,dedupe_key,state,payload,deadline)
        SELECT gen_random_uuid(),d.user_id,'control','dispatch','dispatch:'||d.id::text,'queued',
            jsonb_build_object('dispatch_id',d.id),LEAST(t.expires_at,e.occurred_at+t.max_delay_ms*interval '1 millisecond')
        FROM event_dispatches d JOIN subscriptions s ON s.id=d.subscription_id JOIN tasks t ON t.id=s.task_id
        JOIN events e ON e.id=d.event_id AND e.device_id=d.device_id JOIN watches w ON w.id=s.watch_id
        WHERE d.user_id=$1 AND d.device_id=$2 AND d.state='pending' AND s.state='active' AND t.intent_state='active'
        AND t.lifecycle_state='open' AND (t.active_run_id IS NULL OR w.rule->'emit'->>'on_new_subscription'<>'future_only')
        AND LEAST(t.expires_at,e.occurred_at+t.max_delay_ms*interval '1 millisecond')>now()
        AND (w.rule->'emit'->>'on_new_subscription'<>'future_only' OR NOT EXISTS(SELECT 1 FROM event_dispatches earlier
            WHERE earlier.subscription_id=d.subscription_id AND earlier.state='pending' AND (earlier.created_at,earlier.id)<(d.created_at,d.id)))
        AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.user_id=d.user_id AND j.dedupe_key='dispatch:'||d.id::text)
        ORDER BY d.created_at,d.id LIMIT $3 ON CONFLICT(user_id,dedupe_key) DO NOTHING`, owner, device, limit)
	return err
}

func (s *Service) Dispatch(ctx context.Context, l jobs.Lease) ([]byte, error) {
	var in struct {
		ID string `json:"dispatch_id"`
	}
	if json.Unmarshal(l.Payload, &in) != nil || !isID(in.ID) {
		return nil, fault.Invalid
	}
	var event, state, runID string
	result, err := withTx(ctx, s.pool, func(tx pgx.Tx) ([]byte, error) {
		epoch, e := auth.Lock(ctx, tx, l.UserID, true)
		if e != nil {
			return nil, e
		}
		var task, conversation, device, window, trigger string
		var version int64
		var eligible bool
		var deadline time.Time
		e = tx.QueryRow(ctx, `SELECT t.id::text,t.conversation_id::text,e.device_id::text,e.window_key,s.id::text,e.id::text,
             t.version,
             (d.state='pending' AND s.state='active' AND s.generation=d.generation AND t.version=d.task_version
                AND t.active_run_id IS NULL AND t.intent_state='active' AND t.lifecycle_state='open'
                AND t.expires_at>now() AND w.active AND w.state='running' AND dev.active
                AND e.config_revision>=w.evaluation_revision AND e.occurred_at+t.max_delay_ms*interval '1 millisecond'>now()),
             LEAST(t.expires_at,e.occurred_at+t.max_delay_ms*interval '1 millisecond')
          FROM event_dispatches d JOIN subscriptions s ON s.id=d.subscription_id JOIN tasks t ON t.id=s.task_id
          JOIN events e ON e.device_id=d.device_id AND e.id=d.event_id JOIN watches w ON w.id=e.watch_id JOIN devices dev ON dev.id=d.device_id
          JOIN jobs j ON j.id=$3 AND j.user_id=d.user_id AND j.state='leased' AND j.lease_token=$4 AND j.lease_until>now()
          WHERE d.id=$1 AND d.user_id=$2 FOR UPDATE OF d,t`, in.ID, l.UserID, l.JobID, l.Token).Scan(
			&task, &conversation, &device, &window, &trigger, &event, &version, &eligible, &deadline)
		if e != nil {
			return nil, notFound(e)
		}
		if !eligible {
			state = "skipped"
			return nil, s.finishDispatch(ctx, tx, l.UserID, device, in.ID, state, "")
		}
		occurrence, e := createReminderOccurrence(ctx, tx, l.UserID, task, trigger, window, deadline)
		if e != nil {
			return nil, e
		}
		if occurrence == "" {
			state = "skipped"
			return nil, s.finishDispatch(ctx, tx, l.UserID, device, in.ID, state, "")
		}
		run, e := s.startReminderRun(ctx, tx, l.UserID, epoch, task, conversation, device, occurrence, version, deadline)
		if e != nil {
			return nil, e
		}
		if e = appendRunTaskEvent(ctx, tx, l.UserID, run, taskEvent{Key: "attempt-started:" + run, Kind: "attempt_started"}); e != nil {
			return nil, e
		}
		state, runID = "dispatched", run
		return nil, s.finishDispatch(ctx, tx, l.UserID, device, in.ID, state, runID)
	})
	if err == nil {
		jobs.Observe(ctx, "device_dispatch_advanced", "event_id", event, "dispatch_id", in.ID, "run_id", runID, "state", state)
	}
	return result, err
}

func createReminderOccurrence(ctx context.Context, tx pgx.Tx, owner, task, trigger, window string, deadline time.Time) (string, error) {
	occurrence := id()
	tag, err := tx.Exec(ctx, `INSERT INTO task_occurrences(id,user_id,task_id,trigger_key,trigger_version,window_key,state,deadline)
	    VALUES($1,$2,$3,$4,1,$5,'claimed',$6) ON CONFLICT(task_id,trigger_key,trigger_version,window_key) DO NOTHING`,
		occurrence, owner, task, trigger, window, deadline)
	if err != nil || tag.RowsAffected() == 0 {
		return "", err
	}
	return occurrence, nil
}

func (s *Service) startReminderRun(ctx context.Context, tx pgx.Tx, owner string, epoch int64, task, conversation, device, occurrence string, version int64, deadline time.Time) (string, error) {
	run, err := s.runtime.CreateTx(ctx, tx, owner, epoch, agent.Spec{Aggregate: "task:" + task, Profile: eventProfile,
		OriginDevice: device, Deadline: deadline, MaxSteps: 1, MaxCost: 1})
	if err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE tasks SET active_run_id=$2 WHERE id=$1 AND user_id=$3`, task, run, owner); err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE task_occurrences SET run_id=$2,state='running' WHERE id=$1 AND user_id=$3`, occurrence, run, owner); err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO conversation_runs(run_id,user_id,conversation_id,context_version,occurrence_id,task_version,memory_epoch)
	    SELECT $1,c.user_id,c.id,c.context_version,$4,$5,u.memory_epoch FROM conversations c JOIN user_control u ON u.user_id=c.user_id
	    WHERE c.id=$2 AND c.user_id=$3`, run, conversation, owner, occurrence, version); err != nil {
		return "", err
	}
	return run, nil
}

func (s *Service) finishDispatch(ctx context.Context, tx pgx.Tx, owner, device, dispatch, state, run string) error {
	if _, err := tx.Exec(ctx, `UPDATE event_dispatches SET state=$2,run_id=NULLIF($3,'')::uuid,updated_at=now() WHERE id=$1 AND state='pending'`, dispatch, state, run); err != nil {
		return err
	}
	return s.queueDispatches(ctx, tx, owner, device, 1)
}

func (s *Service) EventRun(ctx context.Context, l jobs.Lease) ([]byte, error) {
	// Matched-rule notifications relay an already-confirmed instruction without re-evaluating private samples.
	var task, conversation, kind string
	var instruction []byte
	err := s.pool.QueryRow(ctx, `SELECT t.id::text,cr.conversation_id::text,t.instruction,t.kind FROM conversation_runs cr
       JOIN task_occurrences o ON o.id=cr.occurrence_id JOIN tasks t ON t.id=o.task_id
       WHERE cr.run_id=$1 AND cr.user_id=$2 AND t.version=cr.task_version AND t.active_run_id=$1 AND t.intent_state='active'
         AND t.lifecycle_state='open' AND t.expires_at>now()`, l.RunID, l.UserID).Scan(&task, &conversation, &instruction, &kind)
	if err != nil {
		return nil, notFound(err)
	}
	text, err := s.open(l.UserID, task, "instruction", instruction)
	if err != nil {
		return nil, err
	}
	prefix := "提醒条件已满足："
	if kind == "scheduled" {
		prefix = "到时间了："
	}
	message := schema.AssistantMessage(prefix+string(text), nil)
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	body, err := s.seal(l.UserID, conversation, "prepared:"+l.RunID, []byte(message.Content))
	if err != nil {
		return nil, err
	}
	err = s.runtime.FinishWith(stop, l, nil, nil, func(tx pgx.Tx) error {
		var valid bool
		e := tx.QueryRow(stop, `SELECT EXISTS(SELECT 1 FROM tasks t JOIN task_occurrences o ON o.task_id=t.id
            JOIN conversation_runs cr ON cr.occurrence_id=o.id WHERE t.active_run_id=$1 AND cr.run_id=$1 AND
            t.user_id=$2 AND t.intent_state='active' AND t.version=cr.task_version AND t.expires_at>now())`, l.RunID, l.UserID).Scan(&valid)
		if e != nil {
			return e
		}
		if !valid {
			return agent.ErrStale
		}
		_, e = tx.Exec(stop, `INSERT INTO prepared_outputs(run_id,user_id,body,state,deadline) VALUES($1,$2,$3,'pending',$4)`, l.RunID, l.UserID, body, l.Deadline)
		if e != nil {
			return e
		}
		return job(stop, tx, l.UserID, "publish", "publish:"+l.RunID, Object{"run_id": l.RunID}, l.Deadline)
	})
	if err != nil {
		return nil, err
	}
	return nil, agent.ErrSuspended
}
