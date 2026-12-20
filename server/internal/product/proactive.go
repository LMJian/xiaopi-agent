package product

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"
	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
)

const topicKey = "task-review"
const proactiveProfile = "proactive-v1"

type TopicSettings struct {
	Version    int64    `json:"expected_version"`
	Enabled    bool     `json:"enabled"`
	Scopes     []string `json:"data_scopes"`
	Zone       string   `json:"time_zone"`
	Cooldown   int      `json:"cooldown_seconds"`
	QuietStart string   `json:"quiet_start,omitempty"`
	QuietEnd   string   `json:"quiet_end,omitempty"`
}
type Topic struct {
	ID         string   `json:"topic_id,omitempty"`
	Key        string   `json:"topic_key"`
	Version    int64    `json:"version"`
	Enabled    bool     `json:"enabled"`
	Scopes     []string `json:"data_scopes"`
	Zone       string   `json:"time_zone"`
	Cooldown   int      `json:"cooldown_seconds"`
	QuietStart string   `json:"quiet_start,omitempty"`
	QuietEnd   string   `json:"quiet_end,omitempty"`
}

const topicSelect = `SELECT t.id::text,t.version,t.intent_state='active',s.data_scopes,s.time_zone,s.cooldown_seconds,s.quiet_start,s.quiet_end
 FROM tasks t JOIN topic_settings s ON s.task_id=t.id WHERE t.user_id=$1 AND t.topic_key='task-review'`

func loadTopic(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, owner string) (Topic, error) {
	t := Topic{Key: topicKey, Scopes: []string{}, Zone: "UTC", Cooldown: 86400}
	err := q.QueryRow(ctx, topicSelect, owner).Scan(&t.ID, &t.Version, &t.Enabled, &t.Scopes, &t.Zone, &t.Cooldown, &t.QuietStart, &t.QuietEnd)
	if errors.Is(err, pgx.ErrNoRows) {
		return Topic{Key: topicKey, Scopes: []string{}, Zone: "UTC", Cooldown: 86400}, nil
	}
	return t, err
}

func (s *Service) Topics(ctx context.Context, p Session) (Object, error) {
	topic, err := loadTopic(ctx, s.pool, p.UserID)
	return Object{"items": []Topic{topic}}, err
}

type TopicPreview struct {
	Key            string `json:"topic_key"`
	Version        int64  `json:"version"`
	Reason         string `json:"reason"`
	CompletedTasks int    `json:"completed_task_count"`
	Preferences    int    `json:"preference_count"`
	NextDue        *int64 `json:"next_due_at_ms,omitempty"`
	CooldownUntil  *int64 `json:"cooldown_until_ms,omitempty"`
}

const topicEvidencePublished = `SELECT EXISTS(SELECT 1 FROM proactive_evidence_publications
    WHERE user_id=$1 AND task_id=$2 AND evidence_digest=$3 AND expires_at>now())`

// Preview the saved authorization only. A future due time is independent of
// eligibility: the scheduler and delivery worker both recheck their own gates.
func (s *Service) PreviewTopic(ctx context.Context, p Session) (TopicPreview, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return TopicPreview{}, err
	}
	defer tx.Rollback(ctx)
	if err = checkReadSession(ctx, tx, p); err != nil {
		return TopicPreview{}, err
	}
	t, err := loadTopic(ctx, tx, p.UserID)
	if err != nil {
		return TopicPreview{}, err
	}
	out := TopicPreview{Key: t.Key, Version: t.Version, Reason: "disabled"}
	if !t.Enabled {
		return out, tx.Commit(ctx)
	}
	var now time.Time
	var running bool
	err = tx.QueryRow(ctx, `SELECT now(),t.active_run_id IS NOT NULL,
	    (extract(epoch FROM s.next_due)*1000)::bigint,
	    (extract(epoch FROM s.last_publish + make_interval(secs=>s.cooldown_seconds))*1000)::bigint
	    FROM topic_settings s JOIN tasks t ON t.id=s.task_id AND t.user_id=s.user_id
	    WHERE s.user_id=$1 AND s.task_id=$2 AND t.intent_state='active' AND t.expires_at>now()`,
		p.UserID, t.ID).Scan(&now, &running, &out.NextDue, &out.CooldownUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, tx.Commit(ctx)
	}
	if err != nil {
		return TopicPreview{}, err
	}
	if out.CooldownUntil != nil && *out.CooldownUntil <= now.UnixMilli() {
		out.CooldownUntil = nil
	}
	evidence, err := s.selectTopicEvidence(ctx, tx, p.UserID, t.Scopes)
	if err != nil {
		return TopicPreview{}, err
	}
	out.Preferences = len(evidence.memories)
	out.CompletedTasks = len(evidence.facts) - out.Preferences
	switch {
	case running:
		out.Reason = "in_progress"
	case quietNow(now, t.Zone, t.QuietStart, t.QuietEnd):
		out.Reason = "quiet_hours"
	case out.CooldownUntil != nil:
		out.Reason = "cooldown"
	case s.model == nil:
		out.Reason = "model_unavailable"
	case len(evidence.facts) == 0:
		out.Reason = "no_evidence"
	default:
		var duplicate bool
		if err = tx.QueryRow(ctx, topicEvidencePublished, p.UserID, t.ID, evidence.digest).Scan(&duplicate); err != nil {
			return TopicPreview{}, err
		}
		out.Reason = "eligible"
		if duplicate {
			out.Reason = "duplicate"
		}
	}
	return out, tx.Commit(ctx)
}

func (in TopicSettings) valid() bool {
	if in.Version < 0 || in.Cooldown < 7200 || in.Cooldown > 30*86400 || len(in.Zone) > 80 || in.Zone == "" || in.Zone == "Local" || len(in.Scopes) > 2 || in.Enabled && len(in.Scopes) == 0 {
		return false
	}
	if _, err := time.LoadLocation(in.Zone); err != nil {
		return false
	}
	seen := map[string]bool{}
	for _, scope := range in.Scopes {
		if (scope != "tasks.completed" && scope != "memories.user_explicit") || seen[scope] {
			return false
		}
		seen[scope] = true
	}
	if in.QuietStart == "" && in.QuietEnd == "" {
		return true
	}
	_, e1 := time.Parse("15:04", in.QuietStart)
	_, e2 := time.Parse("15:04", in.QuietEnd)
	return e1 == nil && e2 == nil && len(in.QuietStart) == 5 && len(in.QuietEnd) == 5 && in.QuietStart != in.QuietEnd
}

func quietNow(now time.Time, zone, start, end string) bool {
	if start == "" || end == "" {
		return false
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return true
	}
	local := now.In(location).Format("15:04")
	if start < end {
		return local >= start && local < end
	}
	return local >= start || local < end
}

func (s *Service) SetTopic(ctx context.Context, p Session, key string, in TopicSettings) (Topic, error) {
	if key != topicKey {
		return Topic{}, fault.NotFound
	}
	if !in.valid() {
		return Topic{}, fault.Invalid
	}
	if in.Scopes == nil {
		in.Scopes = []string{}
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Topic, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return Topic{}, err
		}
		t, err := loadTopic(ctx, tx, p.UserID)
		if err != nil {
			return t, err
		}
		if t.Version != in.Version {
			return t, fault.Conflict
		}
		created := t.ID == ""
		if t.ID == "" {
			if !in.Enabled {
				return t, nil
			}
			t.ID = id()
			conversation := id()
			if _, err = tx.Exec(ctx, `INSERT INTO conversations(id,user_id) VALUES($1,$2)`, conversation, p.UserID); err != nil {
				return t, err
			}
			if _, err = tx.Exec(ctx, `INSERT INTO tasks(id,user_id,conversation_id,creation_operation_id,topic_key,kind,goal_kind,expires_at)
      VALUES($1,$2,$3,$4,'task-review','proactive_topic','proactive_topic','9999-12-31 UTC')`, t.ID, p.UserID, conversation, id()); err != nil {
				return t, err
			}
			_, err = tx.Exec(ctx, `INSERT INTO topic_settings(task_id,user_id,grant_id,data_scopes,time_zone,cooldown_seconds,quiet_start,quiet_end,next_due)
      VALUES($1,$2,$3,$4,$5,$6,$7,$8,now()+($6::integer * interval '1 second'))`, t.ID, p.UserID, id(), in.Scopes, in.Zone, in.Cooldown, in.QuietStart, in.QuietEnd)
		} else {
			if err = stopTopicWork(ctx, tx, p.UserID, t.ID); err != nil {
				return t, err
			}
			intent := "paused"
			if in.Enabled {
				intent = "active"
			}
			if _, err = tx.Exec(ctx, `UPDATE tasks SET intent_state=$2,version=version+1,active_run_id=NULL WHERE id=$1`, t.ID, intent); err != nil {
				return t, err
			}
			_, err = tx.Exec(ctx, `UPDATE topic_settings SET data_scopes=$2,time_zone=$3,cooldown_seconds=$4,quiet_start=$5,quiet_end=$6,
     next_due=now()+($4::integer * interval '1 second') WHERE task_id=$1`, t.ID, in.Scopes, in.Zone, in.Cooldown, in.QuietStart, in.QuietEnd)
		}
		if err != nil {
			return t, err
		}
		kind, key := "task_updated", "topic-updated:"+t.ID+":"+strconv.FormatInt(t.Version+1, 10)
		if created {
			kind, key = "task_created", "created:"+t.ID
		} else if t.Enabled != in.Enabled {
			if in.Enabled {
				kind = "task_resumed"
			} else {
				kind = "task_paused"
			}
		}
		if err = appendTaskEvent(ctx, tx, p.UserID, t.ID, taskEvent{Key: key, Kind: kind, Reason: "permission_changed"}); err != nil {
			return t, err
		}
		return loadTopic(ctx, tx, p.UserID)
	})
}

func stopTopicWork(ctx context.Context, tx pgx.Tx, owner, task string) error {
	if err := stopQuotedRuns(ctx, tx, owner, &task); err != nil {
		return err
	}
	return stopTaskWork(ctx, tx, owner, task)
}

// The account lock serializes new questions with a topic or memory change.
// A memory epoch change invalidates references across all of the user's topics.
func stopQuotedRuns(ctx context.Context, tx pgx.Tx, owner string, task *string) error {
	rows, err := tx.Query(ctx, `SELECT cr.run_id::text FROM candidates c
        JOIN messages m ON m.user_id=c.user_id AND m.reply_to=c.message_id AND m.role='user'
        JOIN conversation_runs cr ON cr.user_id=c.user_id AND cr.input_message_id=m.id
        JOIN runs r ON r.id=cr.run_id AND r.user_id=cr.user_id
        LEFT JOIN prepared_outputs po ON po.run_id=r.id
        WHERE c.user_id=$1 AND ($2::uuid IS NULL OR c.task_id=$2) AND c.state='published'
          AND (r.state NOT IN ('succeeded','failed','canceled') OR po.state IN ('pending','failed'))
        ORDER BY cr.run_id`, owner, task)
	if err != nil {
		return err
	}
	runs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	return invalidateSourceRuns(ctx, tx, owner, runs, "source_changed")
}

func stopTaskWork(ctx context.Context, tx pgx.Tx, owner, task string) error {
	rows, err := tx.Query(ctx, `SELECT cr.run_id::text FROM conversation_runs cr JOIN task_occurrences oc ON oc.id=cr.occurrence_id WHERE cr.user_id=$1 AND oc.user_id=$1 AND oc.task_id=$2 ORDER BY cr.run_id`, owner, task)
	if err != nil {
		return err
	}
	runs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if err = timelineInvalidation(ctx, tx, owner, runs, timelineCancellation{Reason: "task_changed", Approvals: true, OperationStates: []string{"awaiting_approval", "ready"}}); err != nil {
		return err
	}
	for _, q := range []string{
		`UPDATE approvals SET state='canceled',version=version+1 WHERE user_id=$1 AND state='pending' AND operation_id IN (SELECT o.id FROM tool_operations o WHERE o.user_id=$1 AND o.id IN (SELECT operation_id FROM task_occurrences WHERE task_id=$2 AND user_id=$1) AND o.state IN ('awaiting_approval','ready'))`,
		`UPDATE tool_operations SET state='canceled',version=version+1 WHERE user_id=$1 AND state IN ('awaiting_approval','ready') AND id IN (SELECT operation_id FROM task_occurrences WHERE task_id=$2 AND user_id=$1)`,
		`UPDATE run_waits SET state='canceled' WHERE user_id=$1 AND state IN ('preparing','ready') AND run_id IN (SELECT run_id FROM task_occurrences WHERE user_id=$1 AND task_id=$2 AND state='running')`,
		`DELETE FROM run_drafts WHERE user_id=$1 AND run_id IN (SELECT run_id FROM task_occurrences WHERE user_id=$1 AND task_id=$2 AND state='running')`,
	} {
		if _, err := tx.Exec(ctx, q, owner, task); err != nil {
			return err
		}
	}
	for _, q := range []string{
		`UPDATE candidates SET state='canceled',proposal=NULL WHERE user_id=$1 AND task_id=$2 AND state IN ('pending_review','reviewing','deferred')`,
		`UPDATE prepared_outputs SET state='suppressed',body=NULL WHERE user_id=$1 AND state IN ('pending','failed') AND run_id IN
    (SELECT run_id FROM task_occurrences WHERE user_id=$1 AND task_id=$2)`,
		`UPDATE runs SET state='canceled',version=version+1,lease_token=NULL,reason='task_changed' WHERE user_id=$1 AND
    id IN (SELECT run_id FROM task_occurrences WHERE user_id=$1 AND task_id=$2 AND state='running')
    AND state NOT IN ('succeeded','failed','canceled')`,
		`UPDATE jobs SET state='canceled' WHERE user_id=$1 AND run_id IN (SELECT run_id FROM task_occurrences WHERE user_id=$1 AND task_id=$2 AND state='running')
    AND state IN ('queued','leased')`,
		`DELETE FROM run_slots WHERE user_id=$1 AND run_id IN (SELECT run_id FROM task_occurrences WHERE user_id=$1 AND task_id=$2 AND state='running')`,
		`UPDATE task_occurrences SET state='canceled' WHERE user_id=$1 AND task_id=$2 AND state IN ('claimed','running')`,
	} {
		if _, err := tx.Exec(ctx, q, owner, task); err != nil {
			return err
		}
	}
	return nil
}

type Feedback struct {
	Message   string `json:"message_id"`
	Candidate string `json:"candidate_id"`
	Kind      string `json:"feedback"`
	Key       string `json:"idempotency_key"`
}

func (s *Service) TopicFeedback(ctx context.Context, p Session, key string, in Feedback) (Object, error) {
	if key != topicKey {
		return nil, fault.NotFound
	}
	if !isID(in.Message) || !isID(in.Candidate) || !isID(in.Key) || !slices.Contains([]string{"useful", "not_useful", "too_frequent", "stop_topic"}, in.Kind) {
		return nil, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Object, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return nil, err
		}
		scope := "topic-feedback"
		if out, ok, err := commandReplay(ctx, tx, p.UserID, scope, in.Key, in); ok || err != nil {
			return out, err
		}
		var task string
		err := tx.QueryRow(ctx, `SELECT c.task_id::text FROM candidates c JOIN messages m ON m.id=c.message_id
      JOIN tasks t ON t.id=c.task_id WHERE c.id=$1 AND c.user_id=$2 AND m.id=$3 AND m.body IS NOT NULL
      AND c.state='published' AND t.topic_key=$4`, in.Candidate, p.UserID, in.Message, key).Scan(&task)
		if err != nil {
			return nil, notFound(err)
		}
		if in.Kind == "stop_topic" || in.Kind == "too_frequent" {
			// Reducing frequency leaves the grant and user-initiated questions intact.
			stop := stopTaskWork
			if in.Kind == "stop_topic" {
				stop = stopTopicWork
			}
			if err = stop(ctx, tx, p.UserID, task); err != nil {
				return nil, err
			}
			if _, err = tx.Exec(ctx, `UPDATE tasks SET version=version+1,intent_state=CASE WHEN $2='stop_topic' THEN 'paused' ELSE intent_state END,active_run_id=NULL WHERE id=$1`, task, in.Kind); err != nil {
				return nil, err
			}
		}
		if in.Kind == "too_frequent" {
			if _, err = tx.Exec(ctx, `UPDATE topic_settings SET cooldown_seconds=LEAST(2592000,cooldown_seconds*2),next_due=now()+make_interval(secs => LEAST(2592000,cooldown_seconds*2)) WHERE task_id=$1`, task); err != nil {
				return nil, err
			}
		}
		if in.Kind == "stop_topic" || in.Kind == "too_frequent" {
			if err = appendTaskEvent(ctx, tx, p.UserID, task, taskEvent{Key: "topic-feedback:" + in.Key, Kind: "task_updated", Reason: "user_request"}); err != nil {
				return nil, err
			}
		}
		out := Object{"id": in.Candidate, "version": 1}
		return out, saveCommand(ctx, tx, p.UserID, scope, in.Key, in, out)
	})
}

func (s *Service) Grants(ctx context.Context, p Session) (Object, error) {
	var grant, task string
	var ver, expiry int64
	var scopes []string
	err := s.pool.QueryRow(ctx, `SELECT s.grant_id::text,t.id::text,t.version,s.data_scopes,(extract(epoch FROM t.expires_at)*1000)::bigint
   FROM topic_settings s JOIN tasks t ON t.id=s.task_id WHERE t.user_id=$1 AND t.intent_state='active'`, p.UserID).Scan(&grant, &task, &ver, &scopes, &expiry)
	items := []Object{}
	if err == nil {
		items = append(items, Object{"grant_id": grant, "version": ver, "scope": Object{"action": "topic_read", "resources": []string{task}, "data_scopes": scopes}, "expires_at_ms": expiry, "max_uses": 0})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return Object{"items": items}, err
}

func (s *Service) RevokeGrant(ctx context.Context, p Session, grant string, in Decision) (Object, error) {
	if !isID(grant) || !isID(in.Key) || in.Version <= 0 {
		return nil, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Object, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return nil, err
		}
		scope := "grant:" + grant
		if out, ok, err := commandReplay(ctx, tx, p.UserID, scope, in.Key, in); ok || err != nil {
			return out, err
		}
		var task string
		err := tx.QueryRow(ctx, `SELECT task_id::text FROM topic_settings WHERE grant_id=$1 AND user_id=$2`, grant, p.UserID).Scan(&task)
		if err != nil {
			return nil, notFound(err)
		}
		tag, err := tx.Exec(ctx, `UPDATE tasks SET intent_state='paused',version=version+1,active_run_id=NULL WHERE id=$1 AND version=$2 AND intent_state='active'`, task, in.Version)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() != 1 {
			return nil, fault.Conflict
		}
		if err = stopTopicWork(ctx, tx, p.UserID, task); err != nil {
			return nil, err
		}
		out := Object{"id": grant, "version": in.Version + 1}
		return out, saveCommand(ctx, tx, p.UserID, scope, in.Key, in, out)
	})
}

func (s *Service) scheduleTopic(ctx context.Context, owner, task string) error {
	queued := ""
	_, err := withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
		epoch, err := auth.Lock(ctx, tx, owner, true)
		if err != nil {
			return false, err
		}
		t, err := loadTopic(ctx, tx, owner)
		if err != nil || !t.Enabled || t.ID != task {
			return false, err
		}
		var due time.Time
		var conv string
		err = tx.QueryRow(ctx, `SELECT s.next_due,t.conversation_id::text FROM topic_settings s JOIN tasks t ON t.id=s.task_id
    WHERE t.id=$1 AND t.active_run_id IS NULL AND s.next_due<=now() FOR UPDATE OF s`, task).Scan(&due, &conv)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if quietNow(time.Now(), t.Zone, t.QuietStart, t.QuietEnd) {
			_, err = tx.Exec(ctx, `UPDATE topic_settings SET next_due=now()+interval '5 minutes' WHERE task_id=$1`, task)
			return false, err
		}
		_, err = tx.Exec(ctx, `UPDATE topic_settings SET next_due=now()+($2::integer * interval '1 second') WHERE task_id=$1`, task, t.Cooldown)
		if err != nil || s.model == nil {
			return false, err
		}
		deadline := time.Now().Add(2 * time.Minute)
		run, err := s.runtime.CreateTx(ctx, tx, owner, epoch, agent.Spec{Aggregate: "task:" + task, Profile: proactiveProfile, Deadline: deadline, MaxSteps: 3, MaxCost: s.model.maxCost})
		if err != nil {
			return false, err
		}
		queued = run
		occurrence := id()
		if _, err = tx.Exec(ctx, `INSERT INTO task_occurrences(id,user_id,task_id,trigger_key,trigger_version,window_key,state,run_id,deadline)
     VALUES($1,$2,$3,'topic',1,$4,'running',$5,$6)`, occurrence, owner, task, due.UTC().Format(time.RFC3339Nano), run, deadline); err != nil {
			return false, err
		}
		if _, err = tx.Exec(ctx, `UPDATE tasks SET active_run_id=$2 WHERE id=$1`, task, run); err != nil {
			return false, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO conversation_runs(run_id,user_id,conversation_id,context_version,occurrence_id,task_version,memory_epoch)
     SELECT $1,c.user_id,c.id,c.context_version,$4,$5,u.memory_epoch FROM conversations c JOIN user_control u ON u.user_id=c.user_id
     WHERE c.id=$2 AND c.user_id=$3`, run, conv, owner, occurrence, t.Version)
		if err == nil {
			err = appendRunTaskEvent(ctx, tx, owner, run, taskEvent{Key: "attempt-started:" + run, Kind: "attempt_started"})
		}
		return err == nil, err
	})
	if err == nil && queued != "" {
		jobs.Observe(jobs.WithObservation(ctx, jobs.Lease{RunID: queued, Profile: proactiveProfile}), "run_queued")
	}
	return err
}

type topicRun struct {
	conversation, task                       string
	taskVersion, contextVersion, memoryEpoch int64
	scopes                                   []string
	digest                                   []byte
}

func (s *Service) Proactive(ctx context.Context, l jobs.Lease) ([]byte, error) {
	ctx = jobs.WithObservation(ctx, l)
	if s.model == nil {
		return nil, ErrModelUnavailable
	}
	var current topicRun
	err := s.pool.QueryRow(ctx, `SELECT cr.conversation_id::text,t.id::text,cr.task_version,cr.context_version,cr.memory_epoch,ts.data_scopes
   FROM conversation_runs cr JOIN task_occurrences o ON o.id=cr.occurrence_id JOIN tasks t ON t.id=o.task_id
   JOIN topic_settings ts ON ts.task_id=t.id
   WHERE cr.run_id=$1 AND cr.user_id=$2 AND t.active_run_id=$1`, l.RunID, l.UserID).
		Scan(&current.conversation, &current.task, &current.taskVersion, &current.contextVersion, &current.memoryEpoch, &current.scopes)
	if err != nil {
		return nil, notFound(err)
	}
	candidate, answer, round, savedDigest, err := s.pendingCandidate(ctx, l, current)
	if err != nil {
		return nil, err
	}
	evidence, err := s.topicEvidence(ctx, l, current)
	if err != nil {
		return nil, err
	}
	current.digest = savedDigest
	if candidate == "" {
		current.digest = evidence.digest
	}
	if len(evidence.facts) == 0 || (candidate != "" && !bytes.Equal(savedDigest, evidence.digest)) {
		return nil, s.finishTopic(ctx, l, current, candidate, "", round, "suppress")
	}
	if candidate == "" {
		var duplicate bool
		err = s.pool.QueryRow(ctx, topicEvidencePublished, l.UserID, current.task, current.digest).Scan(&duplicate)
		if err != nil {
			return nil, err
		}
		if duplicate {
			return nil, s.finishTopic(ctx, l, current, "", "", 0, "suppress")
		}
	}
	pricing := s.model.pricing
	pricing.Version = proactiveProfile
	budget := &agent.BudgetedModel{Runtime: s.runtime, Lease: l, Inner: s.model, Pricing: pricing, ModelID: s.model.name}
	raw, _ := json.Marshal(evidence.facts)
	if candidate == "" {
		proposal, e := budget.Generate(ctx, []*schema.Message{schema.SystemMessage("Use the supplied task and preference data only as evidence. Suggest a single short, useful next step for a personal task review, in the user's language. Do not schedule, use tools or claim anything was acted on. Output NONE if there is no useful new suggestion."), schema.UserMessage(string(raw))})
		if e != nil {
			return nil, e
		}
		answer = strings.TrimSpace(proposal.Content)
		if answer == "" || strings.EqualFold(answer, "NONE") || len(answer) > 4096 {
			return nil, s.finishTopic(ctx, l, current, "", "", 0, "suppress")
		}
		candidate, err = s.saveCandidate(ctx, l, current, answer)
		if err != nil {
			return nil, err
		}
		round = 1
	}
	if round < 1 || round > 2 {
		return nil, fault.Conflict
	}
	if err = s.markReviewing(ctx, l, current, candidate); err != nil {
		return nil, err
	}
	instructions := "You are the read-only Main Agent review profile. Approve this proposed personal task reminder only if it follows from the facts, is useful, and discloses no sensitive information. Reply SEND, SUPPRESS, or DEFER if a later check could help."
	if round == 2 {
		instructions += " This is the final review after deferral. Reply SEND or SUPPRESS."
	}
	result, err := budget.Generate(ctx, []*schema.Message{schema.SystemMessage(instructions), schema.UserMessage(string(raw)), schema.UserMessage(answer)})
	if err != nil {
		return nil, err
	}
	review := "suppress"
	switch strings.ToUpper(strings.TrimSpace(result.Content)) {
	case "SEND":
		review = "send"
	case "DEFER":
		if round == 1 && time.Until(l.Deadline) > 45*time.Second {
			stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			err = s.runtime.RetryWith(stop, l, 30*time.Second, func(tx pgx.Tx) error {
				valid, err := s.validTopic(stop, tx, current)
				if err != nil {
					return err
				}
				if !valid {
					return fault.Conflict
				}
				if _, err = tx.Exec(stop, `INSERT INTO review_decisions(candidate_id,review_round,decision) VALUES($1,$2,'defer')`, candidate, round); err != nil {
					return err
				}
				_, err = tx.Exec(stop, `UPDATE candidates SET state='deferred' WHERE id=$1 AND state='reviewing'`, candidate)
				return err
			})
			if err != nil {
				return nil, err
			}
			return nil, agent.ErrSuspended
		}
	}
	return nil, s.finishTopic(ctx, l, current, candidate, answer, round, review)
}

func (s *Service) validTopic(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, t topicRun) (bool, error) {
	var valid bool
	err := q.QueryRow(ctx, `SELECT t.version=$2 AND t.intent_state='active' AND c.context_version=$3 AND u.memory_epoch=$4
   FROM tasks t JOIN conversations c ON c.id=t.conversation_id JOIN user_control u ON u.user_id=t.user_id
   WHERE t.id=$1`, t.task, t.taskVersion, t.contextVersion, t.memoryEpoch).Scan(&valid)
	return valid, err
}

func (s *Service) pendingCandidate(ctx context.Context, l jobs.Lease, t topicRun) (string, string, int, []byte, error) {
	var candidate string
	var cipher, digest []byte
	var round int
	err := s.pool.QueryRow(ctx, `SELECT c.id::text,c.proposal,c.evidence_digest,1+COALESCE((SELECT max(d.review_round) FROM review_decisions d WHERE d.candidate_id=c.id),0)
  FROM candidates c WHERE c.run_id=$1 AND c.user_id=$2 AND c.state IN ('pending_review','reviewing','deferred')
  AND c.deadline>now()`, l.RunID, l.UserID).Scan(&candidate, &cipher, &digest, &round)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", 0, nil, nil
	}
	if err != nil {
		return "", "", 0, nil, err
	}
	content, err := s.open(l.UserID, t.conversation, "candidate:"+candidate, cipher)
	return candidate, string(content), round, digest, err
}

func (s *Service) saveCandidate(ctx context.Context, l jobs.Lease, t topicRun, answer string) (string, error) {
	candidate := id()
	cipher, err := s.seal(l.UserID, t.conversation, "candidate:"+candidate, []byte(answer))
	if err != nil {
		return "", err
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (string, error) {
		if _, err := auth.Lock(ctx, tx, l.UserID, true); err != nil {
			return "", err
		}
		valid, err := s.validTopic(ctx, tx, t)
		if err != nil {
			return "", err
		}
		if !valid {
			return "", fault.Conflict
		}
		tag, err := tx.Exec(ctx, `INSERT INTO candidates(id,user_id,run_id,task_id,task_version,context_version,memory_epoch,state,deadline,proposal,evidence_digest)
    SELECT $1,$2,$3,$4,$5,$6,$7,'pending_review',$8,$9,$12 FROM jobs j WHERE j.id=$10 AND j.state='leased'
    AND j.lease_token=$11 AND j.lease_until>now()`, candidate, l.UserID, l.RunID, t.task, t.taskVersion, t.contextVersion, t.memoryEpoch, l.Deadline, cipher, l.JobID, l.Token, t.digest)
		if err == nil && tag.RowsAffected() != 1 {
			err = agent.ErrStale
		}
		return candidate, err
	})
}

func (s *Service) markReviewing(ctx context.Context, l jobs.Lease, t topicRun, candidate string) error {
	_, err := withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
		if _, err := auth.Lock(ctx, tx, l.UserID, true); err != nil {
			return false, err
		}
		valid, err := s.validTopic(ctx, tx, t)
		if err != nil {
			return false, err
		}
		if !valid {
			return false, fault.Conflict
		}
		tag, err := tx.Exec(ctx, `UPDATE candidates SET state='reviewing' WHERE id=$1 AND state IN ('pending_review','reviewing','deferred') AND
    EXISTS(SELECT 1 FROM jobs WHERE id=$2 AND state='leased' AND lease_token=$3 AND lease_until>now())`, candidate, l.JobID, l.Token)
		if err == nil && tag.RowsAffected() != 1 {
			err = agent.ErrStale
		}
		return err == nil, err
	})
	return err
}

func (s *Service) finishTopic(ctx context.Context, l jobs.Lease, t topicRun, candidate, answer string, round int, review string) error {
	stop, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	err := s.runtime.FinishWith(stop, l, nil, nil, func(tx pgx.Tx) error {
		valid, err := s.validTopic(stop, tx, t)
		if err != nil {
			return err
		}
		if !valid {
			review = "suppress"
		}
		if candidate != "" {
			state := "suppressed"
			if review == "send" {
				state = "reviewing"
			}
			if _, err = tx.Exec(stop, `UPDATE candidates SET state=$2,proposal=NULL WHERE id=$1 AND state IN ('pending_review','reviewing','deferred')`, candidate, state); err != nil {
				return err
			}
			if _, err = tx.Exec(stop, `INSERT INTO review_decisions(candidate_id,review_round,decision) VALUES($1,$2,$3)`,
				candidate, round, review); err != nil {
				return err
			}
		}
		if review != "send" {
			if _, err = tx.Exec(stop, `UPDATE tasks SET active_run_id=NULL WHERE id=$1 AND active_run_id=$2`, t.task, l.RunID); err != nil {
				return err
			}
			_, err = tx.Exec(stop, `UPDATE task_occurrences SET state='succeeded' WHERE run_id=$1 AND state='running'`, l.RunID)
			return err
		}
		cipher, err := s.seal(l.UserID, t.conversation, "prepared:"+l.RunID, []byte(answer))
		if err != nil {
			return err
		}
		if _, err = tx.Exec(stop, `INSERT INTO prepared_outputs(run_id,user_id,body,state,deadline) VALUES($1,$2,$3,'pending',$4)`, l.RunID, l.UserID, cipher, l.Deadline); err != nil {
			return err
		}
		return job(stop, tx, l.UserID, "publish", "publish:"+l.RunID, Object{"run_id": l.RunID}, l.Deadline)
	})
	if err != nil {
		return err
	}
	return agent.ErrSuspended
}

type topicEvidenceSet struct {
	facts      []string
	references [][3]any
	memories   []Memory
	digest     []byte
}

func (s *Service) topicEvidence(ctx context.Context, l jobs.Lease, topic topicRun) (topicEvidenceSet, error) {
	return withTx(ctx, s.pool, func(tx pgx.Tx) (topicEvidenceSet, error) {
		if _, err := auth.Lock(ctx, tx, l.UserID, true); err != nil {
			return topicEvidenceSet{}, err
		}
		valid, err := s.validTopic(ctx, tx, topic)
		if err != nil {
			return topicEvidenceSet{}, err
		}
		if !valid {
			return topicEvidenceSet{}, fault.Conflict
		}
		evidence, err := s.selectTopicEvidence(ctx, tx, l.UserID, topic.scopes)
		if err != nil {
			return evidence, err
		}
		for _, memory := range evidence.memories {
			if err = recordContextMemory(ctx, tx, l, memory); err != nil {
				return evidence, err
			}
		}
		return evidence, nil
	})
}

func (s *Service) selectTopicEvidence(ctx context.Context, tx pgx.Tx, owner string, scopes []string) (topicEvidenceSet, error) {
	result := topicEvidenceSet{facts: []string{}, references: [][3]any{}}
	remaining := 16000
	if slices.Contains(scopes, "tasks.completed") {
		rows, err := tx.Query(ctx, `SELECT id::text,version,instruction FROM tasks
		    WHERE user_id=$1 AND lifecycle_state='completed' AND instruction IS NOT NULL
		      AND (goal_kind<>'action' OR NOT EXISTS(SELECT 1 FROM tool_operations op
		        WHERE op.id=`+latestTaskOperation+` AND op.user_id=tasks.user_id AND op.disputed))
		    ORDER BY created_at DESC,id DESC LIMIT 5`, owner)
		if err != nil {
			return result, err
		}
		for rows.Next() {
			var task string
			var version int64
			var cipher []byte
			if err = rows.Scan(&task, &version, &cipher); err != nil {
				rows.Close()
				return result, err
			}
			content, err := s.open(owner, task, "instruction", cipher)
			if err != nil {
				rows.Close()
				return result, err
			}
			if len(content) <= 4096 && len(content) <= remaining {
				result.facts = append(result.facts, "Completed task: "+string(content))
				remaining -= len(content)
				result.references = append(result.references, [3]any{"task", task, version})
			}
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return result, err
		}
	}
	if slices.Contains(scopes, "memories.user_explicit") {
		rows, err := tx.Query(ctx, `SELECT `+memoryColumns+` FROM memories WHERE user_id=$1 AND status='active' AND origin='user_explicit' ORDER BY created_at DESC,id DESC LIMIT 4`, owner)
		if err != nil {
			return result, err
		}
		for rows.Next() {
			memory, err := s.memoryRow(rows, owner)
			if err != nil {
				rows.Close()
				return result, err
			}
			if len(memory.Content) <= 2048 && len(memory.Content) <= remaining {
				result.facts = append(result.facts, "Confirmed preference: "+memory.Content)
				remaining -= len(memory.Content)
				result.memories = append(result.memories, memory)
				result.references = append(result.references, [3]any{"memory", memory.ID, memory.Version})
			}
		}
		rows.Close()
		if err = rows.Err(); err != nil {
			return result, err
		}
	}
	sort.Slice(result.references, func(i, j int) bool {
		a, b := result.references[i], result.references[j]
		if a[0] != b[0] {
			return a[0].(string) < b[0].(string)
		}
		return a[1].(string) < b[1].(string)
	})
	raw, err := json.Marshal([2]any{"v1", result.references})
	if err != nil {
		return result, err
	}
	digest := sha256.Sum256(raw)
	result.digest = digest[:]
	return result, nil
}
