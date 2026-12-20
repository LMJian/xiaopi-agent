package product

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/fault"
)

type Condition struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Operator string `json:"operator,omitempty"`
	Value    int64  `json:"value,omitempty"`
	Place    string `json:"place_ref,omitempty"`
	Activity string `json:"activity,omitempty"`
}
type Rule struct {
	Op     string `json:"op"`
	Window struct {
		Kind string `json:"kind"`
		Zone string `json:"time_zone"`
	} `json:"window"`
	Conditions []Condition `json:"conditions"`
	Emit       struct {
		Kind string `json:"kind"`
		New  string `json:"on_new_subscription"`
	} `json:"emit"`
}

func (r Rule) isDeparture() bool {
	return len(r.Conditions) == 1 && r.Conditions[0].Kind == "location.exited"
}

func (r Rule) validate() error {
	if r.Op != "all" || r.Emit.Kind != "once_per_window" ||
		len(r.Conditions) < 1 || len(r.Conditions) > 8 {
		return fault.Invalid
	}
	if r.Window.Zone == "" || r.Window.Zone == "Local" || len(r.Window.Zone) > 128 {
		return fault.Invalid
	}
	if _, err := time.LoadLocation(r.Window.Zone); err != nil {
		return fault.Invalid
	}
	if r.Emit.New == "future_only" {
		if len(r.Conditions) != 1 {
			return fault.Invalid
		}
		c := r.Conditions[0]
		if c.ID == "" || len(c.ID) > 40 || c.Operator != "" || c.Value != 0 || (c.Kind != "location.exited" && c.Place != "") {
			return fault.Invalid
		}
		switch c.Kind {
		case "location.exited":
			if r.Window.Kind == "completion" && (c.Place == "home" || c.Place == "work") && c.Activity == "" {
				return nil
			}
		case "health.workout.completed":
			if r.Window.Kind == "completion" && slices.Contains([]string{"any", "running", "walking", "cycling"}, c.Activity) {
				return nil
			}
		case "health.sleep.completed":
			if r.Window.Kind == "local_day" && c.Activity == "" {
				return nil
			}
		}
		return fault.Invalid
	}
	if r.Window.Kind != "local_day" || r.Emit.New != "recheck" {
		return fault.Invalid
	}
	names := map[string]bool{}
	for _, c := range r.Conditions {
		if c.ID == "" || len(c.ID) > 40 || names[c.ID] || c.Activity != "" {
			return fault.Invalid
		}
		names[c.ID] = true
		switch c.Kind {
		case "health.daily_steps":
			if c.Operator != "gte" || c.Value < 1 || c.Value > 100000 || c.Place != "" {
				return fault.Invalid
			}
		case "location.entered":
			if c.Place != "home" || c.Value != 0 || c.Operator != "" {
				return fault.Invalid
			}
		default:
			return fault.Invalid
		}
	}
	return nil
}

type ReminderGoal struct {
	ID      string `json:"goal_id"`
	Version int64  `json:"expected_version"`
}

type CreateTask struct {
	SuggestedBy  *ReminderGoal  `json:"suggested_by_goal,omitempty"`
	Kind         string         `json:"kind"`
	Goal         string         `json:"goal_kind"`
	Instruction  string         `json:"instruction"`
	Conversation string         `json:"conversation_id"`
	Device       string         `json:"origin_device_id,omitempty"`
	Expires      int64          `json:"expires_at_ms"`
	Delay        int64          `json:"max_delay_ms,omitempty"`
	Rule         *Rule          `json:"rule,omitempty"`
	Schedule     *ScheduleInput `json:"schedule,omitempty"`
	Key          string         `json:"idempotency_key"`
}

func (in CreateTask) validate() error {
	instruction := strings.TrimSpace(in.Instruction)
	expires := time.UnixMilli(in.Expires)
	now := time.Now()
	if instruction == "" || len(instruction) > 8192 || !expires.After(now) || expires.After(now.AddDate(1, 0, 0)) ||
		in.Goal != "notify" || in.Delay < 0 || in.Delay > 86400000 {
		return fault.Invalid
	}
	switch in.Kind {
	case "event":
		if in.Rule != nil && in.Schedule == nil {
			return in.Rule.validate()
		}
	case "scheduled":
		if in.Rule == nil && in.Schedule != nil && in.Delay <= scheduleMaxDelay {
			return in.Schedule.validate(now, in.Expires)
		}
	}
	return fault.Invalid
}

func (s *Service) CreateTask(ctx context.Context, p Session, in CreateTask) (Object, error) {
	if !isID(in.Key) || !isID(in.Conversation) || !isID(in.Device) {
		return nil, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Object, error) {
		epoch, err := s.auth.CheckUserTx(ctx, tx, p)
		if err != nil {
			return nil, err
		}
		if out, ok, err := commandReplay(ctx, tx, p.UserID, "task-create", in.Key, in); err != nil || ok {
			return out, err
		}
		if err = in.validate(); err != nil {
			return nil, err
		}
		// A draft is independent once accepted. Reject stale suggestions before any write.
		if goal := in.SuggestedBy; goal != nil {
			if !isID(goal.ID) || goal.Version <= 0 {
				return nil, fault.Invalid
			}
			var eligible bool
			err := tx.QueryRow(ctx, `SELECT g.state='active' AND g.version=$3
                FROM goals g JOIN goal_progress_config c ON c.user_id=g.user_id AND c.goal_id=g.id
                WHERE g.user_id=$1 AND g.id=$2 FOR UPDATE OF g`, p.UserID, goal.ID, goal.Version).Scan(&eligible)
			if err != nil {
				return nil, notFound(err)
			}
			if !eligible {
				return nil, fault.Conflict
			}
		}
		operation := id()
		hash := hex.EncodeToString(digest(in))
		if _, err = tx.Exec(ctx, `INSERT INTO tool_operations(id,user_id,auth_epoch,action,arguments_digest,state,result_provenance,expires_at)
        VALUES($1,$2,$3,'task.create',$4,'succeeded','user_confirmed',$5)`, operation, p.UserID, epoch, hash, time.UnixMilli(in.Expires)); err != nil {
			return nil, err
		}
		out, err := s.createTaskTx(ctx, tx, p.UserID, operation, in)
		if err != nil {
			return nil, err
		}
		return out, saveCommand(ctx, tx, p.UserID, "task-create", in.Key, in, out)
	})
}

func (s *Service) createTaskTx(ctx context.Context, tx pgx.Tx, owner, op string, in CreateTask) (Object, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	instruction := strings.TrimSpace(in.Instruction)
	expires := time.UnixMilli(in.Expires)
	task := id()
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM conversations WHERE id=$1 AND user_id=$2) AND
            NOT EXISTS(SELECT 1 FROM conversation_digest_sources WHERE conversation_id=$1 AND user_id=$2) AND
            EXISTS(SELECT 1 FROM devices WHERE id=$3 AND user_id=$2 AND active)`, in.Conversation, owner, in.Device).Scan(&ok)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fault.NotFound
	}

	body, err := s.seal(owner, task, "instruction", []byte(instruction))
	if err != nil {
		return nil, err
	}
	delay := in.Delay
	if delay == 0 {
		delay = 900000
		if in.Rule != nil && in.Rule.Emit.New == "future_only" && !in.Rule.isDeparture() {
			delay = 6 * 60 * 60 * 1000
		}
	}
	t, err := scanTask(tx.QueryRow(ctx, `INSERT INTO tasks(id,user_id,conversation_id,origin_device_id,creation_operation_id,kind,goal_kind,instruction,expires_at,max_delay_ms)
            VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) RETURNING `+taskColumns, task, owner, in.Conversation, in.Device, op, in.Kind, in.Goal, body, expires, delay))
	if err != nil {
		return nil, err
	}
	if in.Kind == "scheduled" {
		var open int
		if err = tx.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE user_id=$1 AND kind='scheduled'
		    AND lifecycle_state='open' AND intent_state<>'canceled' AND expires_at>now()`, owner).Scan(&open); err != nil {
			return nil, err
		}
		if open > scheduleBatchSize {
			return nil, fault.Limited
		}
		if err = putSchedule(ctx, tx, owner, task, "active", *in.Schedule, in.Expires); err != nil {
			return nil, err
		}
	} else if err = s.installEventWatch(ctx, tx, owner, task, in); err != nil {
		return nil, err
	}
	if err = appendTaskEvent(ctx, tx, owner, t.ID, taskEvent{Key: "created:" + t.ID, Kind: "task_created"}); err != nil {
		return nil, err
	}
	return s.taskReceipt(ctx, tx, owner, task)
}

func (s *Service) installEventWatch(ctx context.Context, tx pgx.Tx, owner, task string, in CreateTask) error {
	var revision int64
	err := tx.QueryRow(ctx, `UPDATE devices SET listener_revision=listener_revision+1 WHERE id=$1 AND user_id=$2 RETURNING listener_revision`, in.Device, owner).Scan(&revision)
	if err != nil {
		return notFound(err)
	}

	watchKey := hex.EncodeToString(digest(in.Rule))
	if in.Rule.Emit.New == "future_only" {
		// Per-task cutoffs stay stable when another completion reminder is added.
		watchKey = hex.EncodeToString(digest([]string{watchKey, task}))
	}
	var watch string
	err = tx.QueryRow(ctx, `SELECT id::text FROM watches WHERE user_id=$1 AND device_id=$2 AND watch_key=$3 AND active`, owner, in.Device, watchKey).Scan(&watch)
	if errors.Is(err, pgx.ErrNoRows) {
		var n int
		if err = tx.QueryRow(ctx, `SELECT count(*) FROM watches WHERE user_id=$1 AND device_id=$2 AND active`, owner, in.Device).Scan(&n); err != nil {
			return err
		}
		if n >= 16 {
			return fault.Limited
		}
		watch = id()
		_, err = tx.Exec(ctx, `INSERT INTO watches(id,user_id,device_id,watch_key,rule,evaluation_revision) VALUES($1,$2,$3,$4,$5,$6)`, watch, owner, in.Device, watchKey, in.Rule, revision)
	} else if err == nil {
		// An additional subscription needs a fresh device evaluation, even when its OS listener is shared.
		_, err = tx.Exec(ctx, `UPDATE watches SET evaluation_revision=$2,state='blocked' WHERE id=$1`, watch, revision)
		if err == nil {
			_, err = tx.Exec(ctx, `UPDATE subscriptions SET state='pending_config' WHERE watch_id=$1 AND state='active'`, watch)
		}
	}
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO subscriptions(id,user_id,task_id,watch_id,active_from_revision,state)
            VALUES($1,$2,$3,$4,$5,'pending_config')`, id(), owner, task, watch, revision)
	if err != nil {
		return err
	}
	if _, err = s.writeConfig(ctx, tx, owner, in.Device, revision); err != nil {
		return err
	}
	return nil
}

type WatchSpec struct {
	Key        string `json:"watch_key"`
	ID         string `json:"watch_instance_id"`
	Schema     int    `json:"schema_version"`
	Connector  string `json:"connector_key"`
	Event      string `json:"event_name"`
	Evaluation int64  `json:"evaluation_revision"`
	Rule       Rule   `json:"rule"`
	Expiry     int64  `json:"expires_at_ms"`
	Effective  *int64 `json:"effective_from_ms,omitempty"`
}

func (s *Service) writeConfig(ctx context.Context, tx pgx.Tx, owner, device string, revision int64) (Object, error) {
	rows, err := tx.Query(ctx, `SELECT w.watch_key,w.id::text,w.evaluation_revision,w.rule,
        (extract(epoch FROM max(t.expires_at))*1000)::bigint,
        CASE WHEN w.rule->'emit'->>'on_new_subscription'='future_only' THEN (extract(epoch FROM w.effective_from)*1000)::bigint END
        FROM watches w JOIN subscriptions sub ON sub.watch_id=w.id JOIN tasks t ON t.id=sub.task_id
        WHERE w.user_id=$1 AND w.device_id=$2 AND w.active AND sub.state<>'retired' AND t.intent_state='active' AND t.lifecycle_state='open' AND t.expires_at>now()
        GROUP BY w.id ORDER BY w.watch_key LIMIT 16`, owner, device)
	if err != nil {
		return nil, err
	}
	out := make([]WatchSpec, 0)
	for rows.Next() {
		var w WatchSpec
		var raw []byte
		if err = rows.Scan(&w.Key, &w.ID, &w.Evaluation, &raw, &w.Expiry, &w.Effective); err != nil {
			rows.Close()
			return nil, err
		}
		if err = json.Unmarshal(raw, &w.Rule); err != nil {
			rows.Close()
			return nil, err
		}
		w.Schema, w.Connector, w.Event = 1, "on-device", "rule.matched"
		out = append(out, w)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	hash, err := configDigest(out)
	if err != nil {
		return nil, err
	}
	config := Object{"mode": "snapshot", "base_revision": 0, "revision": revision, "config_digest": hash, "upserts": out, "removed_watch_keys": []string{}}
	_, err = tx.Exec(ctx, `INSERT INTO listener_configs(user_id,device_id,revision,config_digest,snapshot)
        VALUES($1,$2,$3,$4,$5)`, owner, device, revision, hash, config)
	return config, err
}

// configDigest hashes the full watch list in watch_key order with sorted object keys.
func configDigest(watches []WatchSpec) (string, error) {
	raw, err := json.Marshal(watches)
	if err != nil {
		return "", err
	}
	var normalized any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err = decoder.Decode(&normalized); err != nil {
		return "", err
	}
	var result bytes.Buffer
	encoder := json.NewEncoder(&result)
	encoder.SetEscapeHTML(false)
	if err = encoder.Encode(normalized); err != nil {
		return "", err
	}
	hash := sha256.Sum256(bytes.TrimSuffix(result.Bytes(), []byte("\n")))
	return hex.EncodeToString(hash[:]), nil
}

func (s *Service) Listeners(ctx context.Context, p Session, since int64) (Object, error) {
	if since < 0 {
		return nil, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Object, error) {
		if err := s.checkDevice(ctx, tx, p); err != nil {
			return nil, err
		}
		var revision, receiptSeq int64
		err := tx.QueryRow(ctx, `SELECT listener_revision,listener_receipt_seq FROM devices WHERE user_id=$1 AND id=$2`, p.UserID, p.DeviceID).Scan(&revision, &receiptSeq)
		if err != nil {
			return nil, notFound(err)
		}
		if revision == 0 {
			empty := []WatchSpec{}
			return Object{"mode": "snapshot", "base_revision": 0, "revision": 0, "receipt_seq": receiptSeq, "config_digest": hex.EncodeToString(digest(empty)), "upserts": empty, "removed_watch_keys": []string{}}, nil
		}
		// The stored full snapshot is also the authority for receipt and event validation.
		var raw []byte
		err = tx.QueryRow(ctx, `SELECT snapshot FROM listener_configs WHERE user_id=$1 AND device_id=$2 AND revision=$3`, p.UserID, p.DeviceID, revision).Scan(&raw)
		if err != nil {
			return nil, notFound(err)
		}
		var config Object
		if err = json.Unmarshal(raw, &config); err != nil {
			return nil, err
		}
		config["receipt_seq"] = receiptSeq
		if since == 0 || since >= revision {
			return config, nil
		}
		var previous []byte
		err = tx.QueryRow(ctx, `SELECT snapshot FROM listener_configs WHERE user_id=$1 AND device_id=$2 AND revision=$3`,
			p.UserID, p.DeviceID, since).Scan(&previous)
		if errors.Is(err, pgx.ErrNoRows) {
			return config, nil
		}
		if err != nil {
			return nil, err
		}
		type full struct {
			Upserts []WatchSpec `json:"upserts"`
		}
		var from, to full
		if err = json.Unmarshal(previous, &from); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &to); err != nil {
			return nil, err
		}
		known := map[string][]byte{}
		for _, watch := range from.Upserts {
			known[watch.Key] = digest(watch)
		}
		updated := []WatchSpec{}
		for _, watch := range to.Upserts {
			if !bytes.Equal(known[watch.Key], digest(watch)) {
				updated = append(updated, watch)
			}
			delete(known, watch.Key)
		}
		removed := []string{}
		for key := range known {
			removed = append(removed, key)
		}
		sort.Strings(removed)
		return Object{"mode": "delta", "base_revision": since, "revision": revision, "receipt_seq": receiptSeq, "config_digest": config["config_digest"],
			"upserts": updated, "removed_watch_keys": removed}, nil
	})
}

type WatchResult struct {
	ID     string `json:"watch_instance_id"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}
type ListenerReceipt struct {
	Seq      int64         `json:"receipt_seq"`
	Revision int64         `json:"installed_revision"`
	Results  []WatchResult `json:"watch_results"`
}

func (s *Service) Receipt(ctx context.Context, p Session, in ListenerReceipt) (Object, error) {
	if in.Seq < 1 || in.Revision < 0 || len(in.Results) > 16 {
		return nil, fault.Invalid
	}
	// Swift encodes UUIDs in uppercase. Normalize before matching the issued configuration and hashing retries.
	in.Results = slices.Clone(in.Results)
	for i := range in.Results {
		if !isID(in.Results[i].ID) {
			return nil, fault.Invalid
		}
		in.Results[i].ID = strings.ToLower(in.Results[i].ID)
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Object, error) {
		if err := s.checkDevice(ctx, tx, p); err != nil {
			return nil, err
		}
		var revision, seq int64
		var previous []byte
		err := tx.QueryRow(ctx, `SELECT listener_revision,listener_receipt_seq,listener_receipt_digest FROM devices WHERE id=$1 AND user_id=$2 FOR UPDATE`, p.DeviceID, p.UserID).Scan(&revision, &seq, &previous)
		if err != nil {
			return nil, notFound(err)
		}
		hash := digest(in)
		out := Object{"id": p.DeviceID, "version": revision}
		if in.Seq == seq && bytes.Equal(previous, hash) {
			return out, nil
		}
		if in.Seq <= seq || in.Revision != revision {
			return nil, fault.Conflict
		}
		issued := struct {
			Upserts []WatchSpec `json:"upserts"`
		}{}
		if revision > 0 {
			var raw []byte
			err = tx.QueryRow(ctx, `SELECT snapshot FROM listener_configs WHERE user_id=$1 AND device_id=$2 AND revision=$3`, p.UserID, p.DeviceID, revision).Scan(&raw)
			if err != nil {
				return nil, err
			}
			if err = json.Unmarshal(raw, &issued); err != nil {
				return nil, err
			}
		}
		if len(in.Results) != len(issued.Upserts) {
			return nil, fault.Invalid
		}
		eligible := map[string]bool{}
		for _, w := range issued.Upserts {
			eligible[w.ID] = true
		}
		for _, result := range in.Results {
			if !eligible[result.ID] || len(result.Reason) > 100 {
				return nil, fault.Invalid
			}
			delete(eligible, result.ID)
			state := result.State
			if state != "running" && state != "blocked" && state != "failed" && state != "stopped" {
				return nil, fault.Invalid
			}
			_, err = tx.Exec(ctx, `UPDATE watches SET state=$2 WHERE id=$1 AND active`, result.ID, state)
			if err != nil {
				return nil, err
			}
			subState := "blocked"
			if state == "running" {
				subState = "active"
			}
			_, err = tx.Exec(ctx, `UPDATE subscriptions s SET state=$2 FROM tasks t WHERE s.task_id=t.id AND s.watch_id=$1 AND s.state<>'retired'
                AND t.intent_state='active' AND t.lifecycle_state='open' AND t.expires_at>now() AND s.active_from_revision<=$3`,
				result.ID, subState, revision)
			if err != nil {
				return nil, err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE devices SET listener_receipt_seq=$2,listener_receipt_digest=$3 WHERE id=$1`, p.DeviceID, in.Seq, hash)
		if err != nil {
			return nil, err
		}
		return out, s.queueDispatches(ctx, tx, p.UserID, p.DeviceID, dispatchBatchSize)
	})
}
