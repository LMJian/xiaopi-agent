package product

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
)

const acceptanceCalendarText = "TEST_CALENDAR 「synthetic appointment」 2027-01-02 20:00–20:05 UTC"

func acceptanceCalendar(t *testing.T, ctx context.Context, s *Service, user Session) (Conversation, Accepted, Approval) {
	t.Helper()
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	run, err := s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: acceptanceCalendarText})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	page, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	items := page["items"].([]Approval)
	if len(items) != 1 {
		t.Fatalf("expected one calendar approval, got %d", len(items))
	}
	return conversation, run, items[0]
}

func acceptanceCommand(t *testing.T, ctx context.Context, s *Service, user, device Session, approval Approval) Command {
	t.Helper()
	_, err := s.Decide(ctx, user, approval.ID, Decision{Version: approval.Version, Choice: "allow", Key: id()})
	check(t, err)
	page, err := s.Commands(ctx, device)
	check(t, err)
	items := page["items"].([]Command)
	if len(items) != 1 {
		t.Fatalf("expected one calendar command, got %d", len(items))
	}
	return items[0]
}

func acceptanceState(t *testing.T, ctx context.Context, s *Service, user Session, operation, want string) Operation {
	t.Helper()
	op, err := s.Operation(ctx, user, operation)
	check(t, err)
	if op.State != want {
		t.Fatalf("operation state %q, want %q", op.State, want)
	}
	return op
}

func TestAcceptanceCalendarUnknownReconciliation(t *testing.T) {
	for _, scenario := range []struct {
		verify, terminal, late string
	}{
		{"confirmed_done", "succeeded", "failed"},
		{"confirmed_not_done", "failed", "succeeded"},
	} {
		t.Run(scenario.verify, func(t *testing.T) {
			ctx, s, user, device := fixture(t)
			_, accepted, approval := acceptanceCalendar(t, ctx, s, user)
			command := acceptanceCommand(t, ctx, s, user, device, approval)
			start := CommandStart{Operation: command.Operation, Digest: command.Digest}
			permit, err := s.StartCommand(ctx, device, command.ID, start)
			check(t, err)
			if permit["granted"] != true {
				t.Fatal("missing first execution permit")
			}
			// Model a committed start with its response lost, and no device result before deadline.
			replay, err := s.StartCommand(ctx, device, command.ID, start)
			check(t, err)
			if replay["granted"] != false {
				t.Fatal("a lost start response granted another write")
			}
			_, err = s.pool.Exec(ctx, `UPDATE tool_operations SET expires_at=now()-interval '1 second' WHERE id=$1`, command.Operation)
			check(t, err)
			check(t, s.maintain(ctx))
			op := acceptanceState(t, ctx, s, user, command.Operation, "unknown")
			uncertain := Resolution{Version: op.Version, Decision: "uncertain", Note: "synthetic unknown", Key: id()}
			marked, err := s.Resolve(ctx, user, op.ID, uncertain)
			check(t, err)
			again, err := s.Resolve(ctx, user, op.ID, uncertain)
			check(t, err)
			if marked.State != "unknown" || again.Version != marked.Version || marked.Provenance != "user_confirmed" {
				t.Fatalf("uncertain result changed or replayed: %#v / %#v", marked, again)
			}

			// A separate Main run must not propose the exact same unresolved write.
			conversation, err := s.CreateConversation(ctx, user, id())
			check(t, err)
			_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: acceptanceCalendarText})
			check(t, err)
			lease, err := s.runtime.Claim(ctx, "agent-shared")
			check(t, err)
			if lease == nil {
				t.Fatal("missing follow-up run")
			}
			wait, _, err := s.runtime.PrepareWait(ctx, *lease, "calendar", "approval")
			check(t, err)
			_, err = s.proposeAction(ctx, *lease, wait, "calendar.create", command.Arguments)
			if !errors.Is(err, fault.Conflict) {
				t.Fatalf("an unresolved calendar write did not fence a duplicate: %v", err)
			}
			check(t, s.runtime.Finish(ctx, *lease, nil, err))

			run, err := s.runtime.Get(ctx, user, accepted.RunID)
			check(t, err)
			check(t, s.CancelRun(ctx, user, run.ID, run.Version))
			resolution := Resolution{Version: marked.Version, Decision: scenario.verify, Note: "synthetic calendar check", Key: id()}
			resolved, err := s.Resolve(ctx, user, op.ID, resolution)
			check(t, err)
			again, err = s.Resolve(ctx, user, op.ID, resolution)
			check(t, err)
			if resolved.State != scenario.terminal || resolved.Version != again.Version {
				t.Fatalf("resolution did not settle once: %#v / %#v", resolved, again)
			}
			result := CommandResult{Operation: command.Operation, Digest: command.Digest, State: scenario.late, Result: Object{"status": "late-fixture"}, Key: id()}
			disputed, err := s.Result(ctx, device, command.ID, result)
			check(t, err)
			if !disputed.Disputed || disputed.State != scenario.terminal {
				t.Fatalf("late conflicting fact replaced the verified outcome: %#v", disputed)
			}
			run, err = s.runtime.Get(ctx, user, run.ID)
			check(t, err)
			if run.State != "canceled" {
				t.Fatalf("late tool result restarted terminal run: %#v", run)
			}
			var queued int
			check(t, s.pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE run_id=$1 AND state IN ('queued','leased')`, run.ID).Scan(&queued))
			if queued != 0 {
				t.Fatalf("terminal run got %d jobs", queued)
			}
		})
	}
}

func TestAcceptanceCalendarExpiryAndDeviceRevocation(t *testing.T) {
	t.Run("never-started-expiry", func(t *testing.T) {
		ctx, s, user, device := fixture(t)
		_, _, approval := acceptanceCalendar(t, ctx, s, user)
		cmd := acceptanceCommand(t, ctx, s, user, device, approval)
		_, err := s.pool.Exec(ctx, `UPDATE tool_operations SET expires_at=now()-interval '1 second' WHERE id=$1`, cmd.Operation)
		check(t, err)
		check(t, s.maintain(ctx))
		acceptanceState(t, ctx, s, user, cmd.Operation, "canceled")
		got, err := s.StartCommand(ctx, device, cmd.ID, CommandStart{Operation: cmd.Operation, Digest: cmd.Digest})
		check(t, err)
		if got["granted"] != false {
			t.Fatal("expired command granted a write")
		}
	})
	t.Run("revocation-before-start", func(t *testing.T) {
		ctx, s, user, device := fixture(t)
		_, _, approval := acceptanceCalendar(t, ctx, s, user)
		cmd := acceptanceCommand(t, ctx, s, user, device, approval)
		check(t, s.auth.RevokeDevice(ctx, user, device.DeviceID))
		_, err := s.StartCommand(ctx, device, cmd.ID, CommandStart{Operation: cmd.Operation, Digest: cmd.Digest})
		if !errors.Is(err, fault.Unauthorized) {
			t.Fatalf("device revocation did not fence the next claim: %v", err)
		}
	})
}

type acceptanceWatchConfig struct {
	Revision int64       `json:"revision"`
	Upserts  []WatchSpec `json:"upserts"`
}

func acceptanceConfig(t *testing.T, ctx context.Context, s *Service, device Session) acceptanceWatchConfig {
	t.Helper()
	object, err := s.Listeners(ctx, device, 0)
	check(t, err)
	raw, err := json.Marshal(object)
	check(t, err)
	var cfg acceptanceWatchConfig
	check(t, json.Unmarshal(raw, &cfg))
	return cfg
}

func acceptanceReminder(t *testing.T, ctx context.Context, s *Service, user, device Session, conversation, ruleJSON string) string {
	t.Helper()
	var rule Rule
	check(t, json.Unmarshal([]byte(ruleJSON), &rule))
	out, err := s.CreateTask(ctx, user, CreateTask{Kind: "event", Goal: "notify", Instruction: "fixture conditions",
		Conversation: conversation, Device: device.DeviceID, Expires: time.Now().Add(time.Hour).UnixMilli(), Rule: &rule, Key: id()})
	check(t, err)
	return out["task_id"].(string)
}

const acceptanceStepRule = `{"op":"all","window":{"kind":"local_day","time_zone":"UTC"},"conditions":[{"id":"steps","kind":"health.daily_steps","operator":"gte","value":5000}],"emit":{"kind":"once_per_window","on_new_subscription":"recheck"}}`
const acceptanceHomeRule = `{"op":"all","window":{"kind":"local_day","time_zone":"UTC"},"conditions":[{"id":"home","kind":"location.entered","place_ref":"home"}],"emit":{"kind":"once_per_window","on_new_subscription":"recheck"}}`

func acceptanceReceipt(t *testing.T, ctx context.Context, s *Service, device Session, cfg acceptanceWatchConfig, seq int64, state string) {
	t.Helper()
	in := ListenerReceipt{Seq: seq, Revision: cfg.Revision}
	for _, watch := range cfg.Upserts {
		in.Results = append(in.Results, WatchResult{ID: watch.ID, State: state})
	}
	_, err := s.Receipt(ctx, device, in)
	check(t, err)
}

func TestAcceptanceSharedWatchRevisionRecoveryAndMixedBatch(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	first := acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
	shared := acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
	cfg := acceptanceConfig(t, ctx, s, device)
	if len(cfg.Upserts) != 1 {
		t.Fatal("identical rules did not share one Watch")
	}
	watch := cfg.Upserts[0].ID
	acceptanceReceipt(t, ctx, s, device, cfg, 1, "blocked")
	var gen int64
	check(t, s.pool.QueryRow(ctx, `SELECT generation FROM subscriptions WHERE task_id=$1 AND state='blocked'`, shared).Scan(&gen))
	acceptanceReceipt(t, ctx, s, device, cfg, 2, "running")
	var after int64
	check(t, s.pool.QueryRow(ctx, `SELECT generation FROM subscriptions WHERE task_id=$1 AND state='active'`, shared).Scan(&after))
	if after != gen {
		t.Fatal("temporary device blockage rebuilt the subscription")
	}
	entry, err := s.Task(ctx, user, first)
	check(t, err)
	_, err = s.TaskIntent(ctx, user, first, UpdateTask{Version: entry.Version, Command: "cancel", Key: id()})
	check(t, err)
	newCfg := acceptanceConfig(t, ctx, s, device)
	if len(newCfg.Upserts) != 1 || newCfg.Upserts[0].ID != watch {
		t.Fatal("canceling one reference removed the shared Watch")
	}
	_, err = s.Receipt(ctx, device, ListenerReceipt{Seq: 3, Revision: cfg.Revision, Results: []WatchResult{{ID: watch, State: "running"}}})
	if !errors.Is(err, fault.Conflict) {
		t.Fatalf("old revision receipt reopened a condition: %v", err)
	}
	// Add an unrelated configuration after the offline device captured its event.
	_ = acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceHomeRule)
	latest := acceptanceConfig(t, ctx, s, device)
	acceptanceReceipt(t, ctx, s, device, latest, 3, "running")
	now := time.Now().UTC()
	event := DeviceEvent{ID: id(), Watch: watch, Revision: newCfg.Revision, At: now.UnixMilli(),
		Window: now.Format("2006-01-02"), Data: Object{"matched": true}}
	conflict := event
	conflict.At -= 100
	late := event
	late.ID = id()
	at := now.Add(-time.Hour)
	late.At, late.Window = at.UnixMilli(), at.Format("2006-01-02")
	mixed, err := s.Ingest(ctx, device, []DeviceEvent{event, conflict, late, event})
	check(t, err)
	if mixed[0]["status"] != "accepted" || mixed[1]["status"] != "rejected" || mixed[1]["code"] != fault.Conflict.Code ||
		mixed[2]["status"] != "accepted" || mixed[3]["status"] != "duplicate" {
		t.Fatalf("unexpected mixed batch: %#v", mixed)
	}
	var storedRevision int64
	check(t, s.pool.QueryRow(ctx, `SELECT config_revision FROM events WHERE device_id=$1 AND id=$2`, device.DeviceID, event.ID).Scan(&storedRevision))
	if storedRevision != event.Revision {
		t.Fatal("offline event revision was rewritten")
	}
	work(t, ctx, s, "control", s.Dispatch)
	work(t, ctx, s, "agent-shared", s.EventRun)
	work(t, ctx, s, "control", s.Publish)
	var count int
	check(t, s.pool.QueryRow(ctx, `SELECT count(*) FROM task_occurrences WHERE user_id=$1 AND state='succeeded'`, user.UserID).Scan(&count))
	if count != 1 {
		t.Fatalf("mixed batch and shared Watch created %d completed occurrences", count)
	}
	var state string
	check(t, s.pool.QueryRow(ctx, `SELECT state FROM subscriptions WHERE task_id=$1`, first).Scan(&state))
	if state != "retired" {
		t.Fatalf("old running receipt restored canceled subscription to %q", state)
	}
}

func TestAcceptanceCalendarReadyCheckpointRecovery(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, run, approval := acceptanceCalendar(t, ctx, s, user)
	var wait string
	check(t, s.pool.QueryRow(ctx, `SELECT id::text FROM run_waits WHERE run_id=$1`, run.RunID).Scan(&wait))
	// Keep the real Eino checkpoint; rewind only the hand-off transaction to its
	// state before MarkWaitReady to simulate the worker dying at that boundary.
	_, err := s.pool.Exec(ctx, `UPDATE run_waits SET state='preparing' WHERE id=$1`, wait)
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE runs SET state='running',checkpoint_ref=NULL WHERE id=$1`, run.RunID)
	check(t, err)
	decision := Decision{Version: approval.Version, Choice: "deny", Key: id()}
	_, err = s.Decide(ctx, user, approval.ID, decision)
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease != nil {
		t.Fatal("approval signal woke the Run before its checkpoint hand-off")
	}
	runtime := agent.New(s.pool, s.auth, []byte("01234567890123456789012345678901"))
	s.runtime = runtime
	check(t, runtime.Recover(ctx))
	check(t, runtime.Recover(ctx))
	_, err = s.Decide(ctx, user, approval.ID, decision)
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	page, err := s.Snapshot(ctx, user, conversation.ID, "", "")
	check(t, err)
	if len(page["messages"].([]Message)) != 2 {
		t.Fatal("recovered calendar wait did not publish one response")
	}
	var signalCount, resumeCount int
	check(t, s.pool.QueryRow(ctx, `SELECT count(*) FROM resume_signals WHERE wait_id=$1 AND consumed`, wait).Scan(&signalCount))
	check(t, s.pool.QueryRow(ctx, `SELECT count(*) FROM jobs WHERE run_id=$1 AND dedupe_key=$2`, run.RunID, "resume:"+wait).Scan(&resumeCount))
	if signalCount != 1 || resumeCount != 1 {
		t.Fatalf("one decision should consume one signal and one resume, got %d / %d", signalCount, resumeCount)
	}
}

func TestAcceptanceExpiredLeaseCannotProposeCalendar(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: acceptanceCalendarText})
	check(t, err)
	var lease *jobs.Lease
	lease, err = s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil {
		t.Fatal("missing calendar run")
	}
	wait, _, err := s.runtime.PrepareWait(ctx, *lease, "calendar", "approval")
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE jobs SET lease_until=now()-interval '1 second' WHERE id=$1`, lease.JobID)
	check(t, err)
	_, err = s.proposeAction(ctx, *lease, wait, "calendar.create", CalendarArguments{TimeZone: "UTC", Title: "synthetic", Start: 1790000000000, End: 1790000300000})
	if !errors.Is(err, agent.ErrStale) {
		t.Fatalf("expired worker could propose an executable operation: %v", err)
	}
}

func TestAcceptanceCalendarApprovalRevocationRace(t *testing.T) {
	ctx, s, user, device := fixture(t)
	_, _, approval := acceptanceCalendar(t, ctx, s, user)
	start := make(chan struct{})
	decision := make(chan error, 1)
	revocation := make(chan error, 1)
	go func() {
		<-start
		_, err := s.Decide(ctx, user, approval.ID, Decision{Version: approval.Version, Choice: "allow", Key: id()})
		decision <- err
	}()
	go func() {
		<-start
		revocation <- s.auth.RevokeDevice(ctx, user, device.DeviceID)
	}()
	close(start)
	err := <-decision
	if err != nil && !errors.Is(err, fault.Conflict) {
		t.Fatalf("an approval race returned an unrelated error: %v", err)
	}
	check(t, <-revocation)
	list, err := s.Commands(ctx, device)
	check(t, err)
	if len(list["items"].([]Command)) != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations WHERE id=$1 AND state='executing'`, approval.Operation) != 0 {
		t.Fatal("revoked device retained executable calendar work")
	}
}

func TestAcceptanceProactiveReviewLeaseRecovery(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	completed := acceptanceReminder(t, ctx, s, user, device, conv.ID, acceptanceStepRule)
	_, err = s.pool.Exec(ctx, `UPDATE tasks SET lifecycle_state='completed' WHERE id=$1`, completed)
	check(t, err)
	topic, err := s.SetTopic(ctx, user, topicKey, TopicSettings{Enabled: true, Zone: "UTC", Cooldown: 7200, Scopes: []string{"tasks.completed"}})
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second' WHERE task_id=$1`, topic.ID)
	check(t, err)
	check(t, s.maintain(ctx))
	work(t, ctx, s, "agent-shared", s.Proactive)
	var candidate, run string
	check(t, s.pool.QueryRow(ctx, `SELECT id::text,run_id::text FROM candidates WHERE task_id=$1 AND state='deferred'`, topic.ID).Scan(&candidate, &run))
	_, err = s.pool.Exec(ctx, `UPDATE jobs SET available_at=now()-interval '1 second' WHERE run_id=$1 AND state='queued'`, run)
	check(t, err)
	crashed, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if crashed == nil || crashed.RunID != run {
		t.Fatal("deferred review was not ready")
	}
	// Simulate a crash after the Review resumed, before a second model step begins.
	_, err = s.pool.Exec(ctx, `UPDATE candidates SET state='reviewing' WHERE id=$1`, candidate)
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE jobs SET lease_until=now()-interval '1 second' WHERE id=$1`, crashed.JobID)
	check(t, err)
	s.runtime = agent.New(s.pool, s.auth, []byte("01234567890123456789012345678901"))
	work(t, ctx, s, "agent-shared", s.Proactive)
	work(t, ctx, s, "control", s.Publish)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM candidates WHERE id=$1 AND state='published'`, candidate) != 1 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps WHERE run_id=$1 AND state='settled'`, run) != 3 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'`, run) != 1 {
		t.Fatal("Review crash reset budget, changed candidate, or duplicated publication")
	}
}

func TestAcceptanceEarlyDecisionBeforeCheckpoint(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	run, err := s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: acceptanceCalendarText})
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil {
		t.Fatal("missing original calendar run")
	}
	wait, _, err := s.runtime.PrepareWait(ctx, *lease, "calendar", "approval")
	check(t, err)
	start := time.Date(2027, 1, 2, 20, 0, 0, 0, time.UTC)
	_, err = s.proposeAction(ctx, *lease, wait, "calendar.create",
		CalendarArguments{TimeZone: "UTC", Title: "synthetic appointment", Start: start.UnixMilli(), End: start.Add(5 * time.Minute).UnixMilli()})
	check(t, err)
	list, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	a := list["items"].([]Approval)[0]
	_, err = s.Decide(ctx, user, a.ID, Decision{Version: a.Version, Key: id(), Choice: "deny"})
	check(t, err)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM resume_signals WHERE wait_id=$1 AND NOT consumed`, wait) != 1 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM checkpoints WHERE run_id=$1::text`, run.RunID) != 0 {
		t.Fatal("decision before checkpoint was not durably retained")
	}
	_, err = s.pool.Exec(ctx, `UPDATE jobs SET lease_until=now()-interval '1 second' WHERE id=$1`, lease.JobID)
	check(t, err)
	s.runtime = agent.New(s.pool, s.auth, []byte("01234567890123456789012345678901"))
	check(t, s.runtime.Recover(ctx))
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM resume_signals WHERE wait_id=$1 AND consumed`, wait) != 1 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations WHERE run_id=$1`, run.RunID) != 1 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'`, run.RunID) != 1 {
		t.Fatal("resuming from a pre-checkpoint crash reran an approval or lost its decision")
	}
}
