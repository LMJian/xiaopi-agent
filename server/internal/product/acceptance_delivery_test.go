package product

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/fault"
)

func acceptanceFault(t *testing.T, table, timing, event, condition string) func() {
	t.Helper()
	url := os.Getenv("TEST_FIXTURE_ADMIN_DATABASE_URL")
	if url == "" {
		t.Skip("test fault requires the isolated fixture's administrator")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, url)
	check(t, err)
	t.Cleanup(func() { _ = conn.Close(ctx) })
	// Constants and generated UUIDs used here belong to a disposable test DB.
	_, err = conn.Exec(ctx, `CREATE FUNCTION acceptance_fail() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'injected acceptance failure'; END $$`)
	check(t, err)
	_, err = conn.Exec(ctx, "CREATE TRIGGER acceptance_fail "+timing+" "+event+" ON "+table+
		" FOR EACH ROW WHEN ("+condition+") EXECUTE FUNCTION acceptance_fail()")
	check(t, err)
	installed := true
	remove := func() {
		if !installed {
			return
		}
		_, err := conn.Exec(ctx, "DROP TRIGGER acceptance_fail ON "+table)
		check(t, err)
		_, err = conn.Exec(ctx, "DROP FUNCTION acceptance_fail()")
		check(t, err)
		installed = false
	}
	t.Cleanup(remove)
	return remove
}

func acceptanceCount(t *testing.T, ctx context.Context, s *Service, stmt string, args ...any) int {
	t.Helper()
	var count int
	check(t, s.pool.QueryRow(ctx, stmt, args...).Scan(&count))
	return count
}

func TestAcceptanceReminderApprovalRollback(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "TEST_REMINDER"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	list, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	approval := list["items"].([]Approval)[0]
	decide := Decision{Key: id(), Version: approval.Version, Choice: "allow"}
	restore := acceptanceFault(t, "tasks", "BEFORE", "INSERT", "NEW.kind='event'")
	_, err = s.Decide(ctx, user, approval.ID, decide)
	if err == nil || !strings.Contains(err.Error(), "injected acceptance failure") {
		t.Fatalf("did not inject the task write failure: %v", err)
	}
	list, err = s.Approvals(ctx, user, "pending", "")
	check(t, err)
	items := list["items"].([]Approval)
	if len(items) != 1 || items[0].Version != approval.Version ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM tasks WHERE user_id=$1`, user.UserID) != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM resume_signals WHERE user_id=$1`, user.UserID) != 0 {
		t.Fatal("failed tool transaction persisted partial approval, task, or signal")
	}
	restore()
	_, err = s.Decide(ctx, user, approval.ID, decide)
	check(t, err)
	_, err = s.Decide(ctx, user, approval.ID, decide)
	check(t, err)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM tasks WHERE user_id=$1`, user.UserID) != 1 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM resume_signals WHERE user_id=$1`, user.UserID) != 1 {
		t.Fatal("successful retry did not create exactly one task and signal")
	}
}

func TestAcceptanceCalendarPublishFailureAndRetry(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, accepted, approval := acceptanceCalendar(t, ctx, s, user)
	cmd := acceptanceCommand(t, ctx, s, user, device, approval)
	permit, err := s.StartCommand(ctx, device, cmd.ID, CommandStart{Operation: cmd.Operation, Digest: cmd.Digest})
	check(t, err)
	if permit["granted"] != true {
		t.Fatal("calendar start was not granted")
	}
	_, err = s.Result(ctx, device, cmd.ID, CommandResult{Operation: cmd.Operation, Digest: cmd.Digest,
		State: "succeeded", Result: Object{"status": "synthetic-write"}, Key: id()})
	check(t, err)
	list, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	task := list["items"].([]Task)[0]
	if task.Occurrence == nil || task.Detail.Stage != "working" || needsAttention(task.Detail) {
		t.Fatal("successful calendar write was shown as a failed publication while the reply was queued")
	}
	_, err = s.RetryTask(ctx, user, task.ID, *task.Occurrence, RetryTask{Version: task.Version, Mode: "publish", Key: id()})
	if !errors.Is(err, fault.Conflict) {
		t.Fatalf("premature publication retry: %v", err)
	}
	work(t, ctx, s, "agent-shared", s.Main)
	first, err := s.runtime.Claim(ctx, "control")
	check(t, err)
	if first == nil || first.Kind != "publish" {
		t.Fatal("missing durable calendar publication")
	}
	restore := acceptanceFault(t, "prepared_outputs", "BEFORE", "UPDATE", "NEW.state='committed'")
	_, err = s.Publish(ctx, *first)
	if err == nil || !strings.Contains(err.Error(), "injected acceptance failure") {
		t.Fatalf("did not exercise publication rollback: %v", err)
	}
	restore()
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'`, accepted.RunID) != 0 {
		t.Fatal("failed publication leaked a message")
	}
	check(t, s.runtime.Finish(ctx, *first, nil, err))
	check(t, s.maintain(ctx))
	list, err = s.Tasks(ctx, user, "", "")
	check(t, err)
	task = list["items"].([]Task)[0]
	if task.Lifecycle != "completed" || task.Occurrence == nil || task.Publication == nil || *task.Publication != "failed" || task.Detail.Stage != "publication_failed" {
		t.Fatalf("failure overwrote a device-confirmed action: %#v", task)
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM tasks WHERE id=$1 AND active_run_id IS NOT NULL`, task.ID) != 0 {
		t.Fatal("failed publication retained the run on a completed task")
	}
	// The execution permit expires independently of the stored publication.
	_, err = s.pool.Exec(ctx, `UPDATE tasks SET expires_at=now()-interval '1 second' WHERE id=$1`, task.ID)
	check(t, err)
	prior := acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps WHERE run_id=$1`, accepted.RunID)
	cmdRetry := RetryTask{Version: task.Version, Mode: "publish", Key: id()}
	_, err = s.RetryTask(ctx, user, task.ID, *task.Occurrence, cmdRetry)
	check(t, err)
	_, err = s.RetryTask(ctx, user, task.ID, *task.Occurrence, cmdRetry)
	check(t, err)
	retry, err := s.runtime.Claim(ctx, "control")
	check(t, err)
	if retry == nil || retry.Kind != "publish" {
		t.Fatal("retry scheduled work besides publication")
	}
	_, err = s.Publish(ctx, *retry)
	check(t, err)
	// Model a lost acknowledgement after commit at the job handler.
	_, err = s.Publish(ctx, *retry)
	check(t, err)
	check(t, s.runtime.Finish(ctx, *retry, nil, nil))
	page, err := s.Snapshot(ctx, user, conversation.ID, "", "")
	check(t, err)
	if len(page["messages"].([]Message)) != 2 ||
		prior != acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps WHERE run_id=$1`, accepted.RunID) ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations WHERE run_id=$1`, accepted.RunID) != 1 {
		t.Fatal("publication replay duplicated message or tool/model execution")
	}
}

func TestAcceptanceFanoutFailureKeepsOtherSubscription(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	bad := acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
	good := acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
	cfg := acceptanceConfig(t, ctx, s, device)
	acceptanceReceipt(t, ctx, s, device, cfg, 1, "running")
	now := time.Now().UTC()
	event := DeviceEvent{ID: id(), Watch: cfg.Upserts[0].ID, Revision: cfg.Revision, At: now.UnixMilli(),
		Window: now.Format("2006-01-02"), Data: Object{"matched": true}}
	items, err := s.Ingest(ctx, device, []DeviceEvent{event})
	check(t, err)
	if items[0]["status"] != "accepted" {
		t.Fatalf("fixture event not accepted: %#v", items)
	}
	restore := acceptanceFault(t, "task_occurrences", "BEFORE", "INSERT", "NEW.task_id='"+bad+"'")
	var failures int
	for range 2 {
		lease, err := s.runtime.Claim(ctx, "control")
		check(t, err)
		if lease == nil || lease.Kind != "dispatch" {
			t.Fatal("failed dispatch prevented another claim")
		}
		_, err = s.Dispatch(ctx, *lease)
		if err != nil {
			if !strings.Contains(err.Error(), "injected acceptance failure") {
				t.Fatal(err)
			}
			failures++
		}
		check(t, s.runtime.Finish(ctx, *lease, nil, err))
	}
	restore()
	if failures != 1 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1`, bad) != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1`, good) != 1 {
		t.Fatal("partial fanout did not isolate a failed dispatch")
	}
	work(t, ctx, s, "agent-shared", s.EventRun)
	work(t, ctx, s, "control", s.Publish)
	done, err := s.Task(ctx, user, good)
	check(t, err)
	if done.Lifecycle != "completed" {
		t.Fatalf("successful dispatch did not publish: %#v", done)
	}
}

func TestAcceptanceParallelConversationDraftFencing(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	a, err := s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "first synthetic request"})
	check(t, err)
	b, err := s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "second synthetic request"})
	check(t, err)
	left, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	right, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if left == nil || right == nil || left.RunID != a.RunID || right.RunID != b.RunID {
		t.Fatal("same conversation did not get independent calculation slots")
	}
	beforeDraft, err := s.Snapshot(ctx, user, conv.ID, "", "")
	check(t, err)
	old := draftWriter{service: s, lease: *left, conversation: conv.ID}
	check(t, old.reset(ctx))
	check(t, old.append(ctx, "obsolete draft"))
	replacement := draftWriter{service: s, lease: *left, conversation: conv.ID}
	check(t, replacement.reset(ctx))
	check(t, replacement.append(ctx, "fresh draft"))
	if err = old.append(ctx, "late old fragment"); !errors.Is(err, agent.ErrStale) {
		t.Fatalf("stale draft generation could still append: %v", err)
	}
	snapshot, err := s.Snapshot(ctx, user, conv.ID, "", "")
	check(t, err)
	drafts := snapshot["draft_snapshots"].([]Object)
	if snapshot["context_version"] != beforeDraft["context_version"] || len(drafts) != 1 || drafts[0]["text"] != "fresh draft" {
		t.Fatalf("draft reset changed context or mixed fragments: %#v", snapshot)
	}
	for _, lease := range []*agent.Lease{right, left} {
		_, err = s.Main(ctx, *lease)
		if !errors.Is(err, agent.ErrSuspended) {
			t.Fatalf("Main did not persist publish job: %v", err)
		}
		work(t, ctx, s, "control", s.Publish)
	}
	snapshot, err = s.Snapshot(ctx, user, conv.ID, "", "")
	check(t, err)
	rows := snapshot["messages"].([]Message)
	if len(rows) != 4 || *rows[2].ReplyTo != b.UserMessageID || *rows[3].ReplyTo != a.UserMessageID || rows[2].Seq >= rows[3].Seq {
		t.Fatalf("out-of-order runs did not follow commit sequence and original source: %#v", rows)
	}
}

func TestAcceptanceTopicQuietConflictAndIndependentTask(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	task := acceptanceReminder(t, ctx, s, user, device, conv.ID, acceptanceStepRule)
	check(t, s.maintain(ctx))
	empty, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if empty != nil {
		t.Fatal("proactive topic ran without consent")
	}
	utc := time.Now().UTC()
	settings := TopicSettings{Enabled: true, Zone: "UTC", Cooldown: 7200, Scopes: []string{"tasks.completed"},
		QuietStart: utc.Add(-time.Hour).Format("15:04"), QuietEnd: utc.Add(time.Hour).Format("15:04")}
	topic, err := s.SetTopic(ctx, user, topicKey, settings)
	check(t, err)
	_, err = s.SetTopic(ctx, user, topicKey, settings)
	if !errors.Is(err, fault.Conflict) {
		t.Fatalf("stale proactive settings did not conflict: %v", err)
	}
	_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second' WHERE task_id=$1`, topic.ID)
	check(t, err)
	check(t, s.maintain(ctx))
	empty, err = s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if empty != nil || acceptanceCount(t, ctx, s, `SELECT count(*) FROM candidates WHERE task_id=$1`, topic.ID) != 0 {
		t.Fatal("quiet hours created proactive work")
	}
	_, err = s.SetTopic(ctx, user, topicKey, TopicSettings{Version: topic.Version, Zone: "UTC", Cooldown: 7200})
	check(t, err)
	still, err := s.Task(ctx, user, task)
	check(t, err)
	if still.Intent != "active" || still.Lifecycle != "open" {
		t.Fatal("disabling the topic also stopped an explicit reminder")
	}
}

func TestAcceptanceSnapshotPaginationAndReplay(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conv, waiting, _ := acceptanceCalendar(t, ctx, s, user)
	next, err := s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "synthetic draft"})
	check(t, err)
	l, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if l == nil || l.RunID != next.RunID {
		t.Fatal("draft fixture has no active Run")
	}
	d := draftWriter{service: s, lease: *l, conversation: conv.ID}
	check(t, d.reset(ctx))
	check(t, d.append(ctx, "durable draft"))
	for range pageSize {
		_, err = s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "synthetic history"})
		check(t, err)
	}
	first, err := s.Snapshot(ctx, user, conv.ID, "", "")
	check(t, err)
	cursor, ok := first["next_cursor"].(string)
	if !ok {
		t.Fatal("history did not paginate")
	}
	second, err := s.Snapshot(ctx, user, conv.ID, cursor, "")
	check(t, err)
	if len(first["messages"].([]Message)) != pageSize || len(second["messages"].([]Message)) != 2 ||
		first["snapshot_seq"] != second["snapshot_seq"] || first["context_version"] != second["context_version"] {
		t.Fatal("snapshot pages did not share one boundary")
	}
	all := append(first["messages"].([]Message), second["messages"].([]Message)...)
	for i := 1; i < len(all); i++ {
		if all[i].Seq <= all[i-1].Seq {
			t.Fatal("duplicate or out-of-order item across snapshot pages")
		}
	}
	recovered := false
	for _, run := range second["runs"].([]Object) {
		if run["run_id"] == waiting.RunID && run["state"] == "waiting_approval" {
			recovered = true
		}
	}
	drafts := second["draft_snapshots"].([]Object)
	if !recovered || len(drafts) != 1 || drafts[0]["text"] != "durable draft" {
		t.Fatal("snapshot did not restore waiting Run and displayable draft")
	}
	from := all[pageSize-2].Seq
	one, err := s.Events(ctx, user, conv.ID, from)
	check(t, err)
	two, err := s.Events(ctx, user, conv.ID, from)
	check(t, err)
	if len(one) == 0 || string(SSE(one)) != string(SSE(two)) {
		t.Fatal("replaying the same cursor produced new events")
	}
	_, err = s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "new conversation revision"})
	check(t, err)
	_, err = s.Snapshot(ctx, user, conv.ID, cursor, "")
	if !errors.Is(err, fault.Conflict) {
		t.Fatalf("pagination silently crossed conversation revisions: %v", err)
	}
}

func TestAcceptanceMemoryVersionFencesReviewAndSource(t *testing.T) {
	ctx, s, user, device := fixture(t)
	source, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	_, err = s.Post(ctx, user, source.ID, PostMessage{ClientID: id(), Content: "my synthetic preference"})
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil {
		t.Fatal("missing memory source Run")
	}
	tool := memoryTool{s: s, lease: *lease}
	_, err = tool.InvokableRun(ctx, `{"content":"fixture preference original"}`)
	check(t, err)
	ms, err := s.Memories(ctx, user, "")
	check(t, err)
	memory := ms["items"].([]Memory)[0]
	raw, err := s.MutateMemory(ctx, user, memory.ID, UpdateMemory{Version: memory.Version, Key: id(), Content: memory.Content}, false)
	check(t, err)
	memory = raw.(Memory)
	check(t, s.runtime.Finish(ctx, *lease, nil, nil))

	setting := TopicSettings{Enabled: true, Zone: "UTC", Cooldown: 7200, Scopes: []string{"memories.user_explicit"}}
	topic, err := s.SetTopic(ctx, user, topicKey, setting)
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second' WHERE task_id=$1`, topic.ID)
	check(t, err)
	check(t, s.maintain(ctx))
	work(t, ctx, s, "agent-shared", s.Proactive)
	var candidate, reviewRun string
	check(t, s.pool.QueryRow(ctx, `SELECT id::text,run_id::text FROM candidates WHERE task_id=$1 AND state='deferred'`, topic.ID).Scan(&candidate, &reviewRun))
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM context_manifests WHERE run_id=$1 AND memory_id=$2 AND memory_version=$3`, reviewRun, memory.ID, memory.Version) != 1 {
		t.Fatal("proactive review consumed a preference without recording its version")
	}
	_, err = s.pool.Exec(ctx, `UPDATE jobs SET available_at=now()-interval '1 second' WHERE run_id=$1 AND state='queued'`, reviewRun)
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Proactive)
	mainConv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	main, err := s.Post(ctx, user, mainConv.ID, PostMessage{ClientID: id(), Content: "fixture preference original"})
	check(t, err)
	reader, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if reader == nil || reader.RunID != main.RunID {
		t.Fatal("missing original Main context reader")
	}
	facts, _, _, err := s.mainContext(ctx, *reader, mainConv.ID, main.UserMessageID, 1, nil)
	check(t, err)
	encodedFacts, err := json.Marshal(facts)
	check(t, err)
	if !strings.Contains(string(encodedFacts), memory.Content) {
		t.Fatalf("Main did not read current preference: %#v", facts)
	}
	wait, cp, err := s.runtime.PrepareWait(ctx, *reader, "memory-fixture", "approval")
	check(t, err)
	store := agent.FencedStore{Runtime: s.runtime, Lease: *reader}
	check(t, store.Set(ctx, cp, []byte("synthetic stale context")))
	check(t, s.runtime.MarkWaitReady(ctx, *reader, wait))
	row, err := s.MutateMemory(ctx, user, memory.ID, UpdateMemory{Version: memory.Version, Key: id(), Content: "fixture preference corrected"}, false)
	check(t, err)
	if row.(Memory).Version != memory.Version+1 {
		t.Fatal("preference edit did not move its version")
	}
	run, err := s.runtime.Get(ctx, user, main.RunID)
	check(t, err)
	if run.State != "canceled" || acceptanceCount(t, ctx, s, `SELECT count(*) FROM checkpoints WHERE run_id=$1::text`, main.RunID) != 0 {
		t.Fatal("stale Main context retained its in-flight checkpoint")
	}
	if _, _, _, err = s.mainContext(ctx, *reader, mainConv.ID, main.UserMessageID, 1, nil); err == nil {
		t.Fatalf("old run read memory after correction: %v", err)
	}
	work(t, ctx, s, "control", s.Publish)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'`, reviewRun) != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE run_id=$1 AND state='suppressed' AND body IS NULL`, reviewRun) != 1 {
		t.Fatal("old suggestion published after preference edit")
	}
	page, err := s.Snapshot(ctx, user, source.ID, "", "")
	check(t, err)
	if len(page["messages"].([]Message)) != 1 {
		t.Fatal("editing preference deleted the independent source message")
	}
	seeded := acceptanceReminder(t, ctx, s, user, device, source.ID, acceptanceStepRule)
	_, err = s.ClearHistory(ctx, user, source.ID, DeleteHistory{Version: page["context_version"].(int64), Through: page["snapshot_seq"].(int64), Key: id()})
	check(t, err)
	ms, err = s.Memories(ctx, user, "")
	check(t, err)
	if len(ms["items"].([]Memory)) != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM memories WHERE id=$1 AND status='revoked' AND content IS NULL`, memory.ID) != 1 {
		t.Fatal("deleting the source failed to invalidate derived memory")
	}
	explicit, err := s.Task(ctx, user, seeded)
	check(t, err)
	if explicit.Intent != "active" || explicit.Instruction == "" {
		t.Fatal("source deletion wiped a separately authorized task")
	}
	_, err = s.Events(ctx, user, source.ID, 0)
	if status, code, _ := fault.Public(err); status != 410 || code != "snapshot_required" {
		t.Fatalf("old event cursor survived history wipe: %v", err)
	}
}

func TestAcceptanceNewWatchReferenceRechecksWithoutReplay(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	old := acceptanceReminder(t, ctx, s, user, device, conv.ID, acceptanceStepRule)
	initial := acceptanceConfig(t, ctx, s, device)
	acceptanceReceipt(t, ctx, s, device, initial, 1, "running")
	now := time.Now().UTC()
	match := DeviceEvent{ID: id(), Watch: initial.Upserts[0].ID, Revision: initial.Revision,
		At: now.UnixMilli(), Window: now.Format("2006-01-02"), Data: Object{"matched": true}}
	_, err = s.Ingest(ctx, device, []DeviceEvent{match})
	check(t, err)
	work(t, ctx, s, "control", s.Dispatch)
	work(t, ctx, s, "agent-shared", s.EventRun)
	// The first reminder has already claimed this window, but its output has not committed.
	fresh := acceptanceReminder(t, ctx, s, user, device, conv.ID, acceptanceStepRule)
	updated := acceptanceConfig(t, ctx, s, device)
	if len(updated.Upserts) != 1 || updated.Upserts[0].ID != match.Watch ||
		updated.Upserts[0].Evaluation <= initial.Upserts[0].Evaluation {
		t.Fatal("fresh subscription did not re-evaluate the same Watch")
	}
	acceptanceReceipt(t, ctx, s, device, updated, 2, "running")
	obsolete := match
	obsolete.ID = id()
	recheck := match
	recheck.ID, recheck.Revision = id(), updated.Revision
	results, err := s.Ingest(ctx, device, []DeviceEvent{obsolete, recheck})
	check(t, err)
	if results[0]["status"] != "rejected" || results[1]["status"] != "accepted" {
		t.Fatalf("new subscription consumed wrong evaluation version: %#v", results)
	}
	// Process each durable dispatch and publication in normal queue order.
	for range 3 {
		lease, err := s.runtime.Claim(ctx, "control")
		check(t, err)
		if lease == nil {
			t.Fatal("missing publication or reevaluated dispatch")
		}
		switch lease.Kind {
		case "publish":
			_, err = s.Publish(ctx, *lease)
		case "dispatch":
			_, err = s.Dispatch(ctx, *lease)
		default:
			t.Fatalf("unexpected work %s", lease.Kind)
		}
		check(t, err)
		check(t, s.runtime.Finish(ctx, *lease, nil, nil))
	}
	work(t, ctx, s, "agent-shared", s.EventRun)
	work(t, ctx, s, "control", s.Publish)
	for _, tid := range []string{old, fresh} {
		if acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1 AND state='succeeded'`, tid) != 1 {
			t.Fatal("same window was replayed or new subscription did not fire")
		}
	}
}

func TestAcceptancePauseStaysPausedThroughConfiguration(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	paused := acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
	other := acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
	initial := acceptanceConfig(t, ctx, s, device)
	acceptanceReceipt(t, ctx, s, device, initial, 1, "running")
	task, err := s.Task(ctx, user, paused)
	check(t, err)
	_, err = s.TaskIntent(ctx, user, paused, UpdateTask{Version: task.Version, Command: "pause", Key: id()})
	check(t, err)
	current := acceptanceConfig(t, ctx, s, device)
	if len(current.Upserts) != 1 || current.Upserts[0].ID != initial.Upserts[0].ID {
		t.Fatal("paused task prevented an independent active Watch reference")
	}
	acceptanceReceipt(t, ctx, s, device, current, 2, "blocked")
	acceptanceReceipt(t, ctx, s, device, current, 3, "running")
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM tasks t JOIN subscriptions s ON s.task_id=t.id
        WHERE (t.id=$1 AND t.intent_state='paused' AND s.state='blocked') OR
        (t.id=$2 AND t.intent_state='active' AND s.state='active')`, paused, other) != 2 {
		t.Fatal("device recovery resumed a paused task or lost an independent task")
	}
}

func TestAcceptanceProactiveSuppressionBeforeDelivery(t *testing.T) {
	for _, change := range []string{"expiry", "authorization", "conversation"} {
		t.Run(change, func(t *testing.T) {
			ctx, s, user, device := fixture(t)
			conversation, err := s.CreateConversation(ctx, user, id())
			check(t, err)
			fact := acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
			_, err = s.pool.Exec(ctx, `UPDATE tasks SET lifecycle_state='completed' WHERE id=$1`, fact)
			check(t, err)
			topic, err := s.SetTopic(ctx, user, topicKey, TopicSettings{
				Enabled: true, Zone: "UTC", Cooldown: 7200, Scopes: []string{"tasks.completed"},
			})
			check(t, err)
			_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second' WHERE task_id=$1`, topic.ID)
			check(t, err)
			scheduling := make(chan error, 2)
			for range 2 {
				go func() { scheduling <- s.scheduleTopic(ctx, user.UserID, topic.ID) }()
			}
			check(t, <-scheduling)
			check(t, <-scheduling)
			if acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1`, topic.ID) != 1 {
				t.Fatal("concurrent schedule exceeded the topic quota")
			}
			work(t, ctx, s, "agent-shared", s.Proactive)
			var run, conv, grant string
			check(t, s.pool.QueryRow(ctx, `SELECT q.run_id::text,t.conversation_id::text,ts.grant_id::text
              FROM candidates q JOIN tasks t ON t.id=q.task_id JOIN topic_settings ts ON ts.task_id=t.id WHERE q.task_id=$1`, topic.ID).
				Scan(&run, &conv, &grant))
			_, err = s.pool.Exec(ctx, `UPDATE jobs SET available_at=now()-interval '1 second' WHERE run_id=$1 AND state='queued'`, run)
			check(t, err)
			work(t, ctx, s, "agent-shared", s.Proactive)
			steps := acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps WHERE run_id=$1`, run)
			switch change {
			case "expiry":
				_, err = s.pool.Exec(ctx, `UPDATE candidates SET deadline=now()-interval '1 second' WHERE run_id=$1`, run)
				check(t, err)
				check(t, s.maintain(ctx))
			case "authorization":
				_, err = s.RevokeGrant(ctx, user, grant, Decision{Version: topic.Version, Key: id()})
				check(t, err)
			case "conversation":
				// An actual message changes the same conversation's context without editing the Review result.
				_, err = s.Post(ctx, user, conv, PostMessage{ClientID: id(), Content: "synthetic user addition"})
				check(t, err)
			}
			work(t, ctx, s, "control", s.Publish)
			if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'`, run) != 0 ||
				acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE run_id=$1 AND state='suppressed' AND body IS NULL`, run) != 1 ||
				acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps WHERE run_id=$1`, run) != steps {
				t.Fatal("stale Review published, retained its output, or called the model again")
			}
		})
	}
}

func TestAcceptanceDisabledNotificationsStillPublishChat(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	_, err = s.SaveNotificationToken(ctx, device, NotificationToken{Token: strings.Repeat("a", 64), Environment: "sandbox", AppVersion: "fixture"})
	check(t, err)
	_, err = s.SaveNotificationToken(ctx, device, NotificationToken{Environment: "sandbox", AppVersion: "fixture"})
	check(t, err)
	run, err := s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "synthetic chat with push disabled"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'`, run.RunID) != 1 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM notifications WHERE user_id=$1`, user.UserID) != 0 {
		t.Fatal("disabled channel dropped Chat output or generated a notification")
	}
}

func TestAcceptanceDeletingAccountFencesInFlightPublication(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	run, err := s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "synthetic queued private content"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	publication, err := s.runtime.Claim(ctx, "control")
	check(t, err)
	if publication == nil || publication.Kind != "publish" {
		t.Fatal("missing in-flight publication")
	}
	check(t, s.auth.DeleteAccount(ctx, user))
	_, err = s.Publish(ctx, *publication)
	if !errors.Is(err, fault.Unauthorized) && !errors.Is(err, agent.ErrStale) {
		t.Fatalf("pending publication retained the deleted account's permission: %v", err)
	}
	check(t, s.Erase(ctx, user.UserID))
	check(t, s.auth.Erase(ctx, user.UserID))
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND body IS NOT NULL`, run.RunID) != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE run_id=$1 AND body IS NOT NULL`, run.RunID) != 0 {
		t.Fatal("late worker left deleted data readable")
	}
}

func TestAcceptanceMainPreservesAcceptedLongMultilingualInput(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)

	input := strings.Repeat("天", 8191) + "终"
	observed := false
	s.model.http = &http.Client{Transport: responseFixture(func(r *http.Request) (*http.Response, error) {
		var request struct {
			Messages []struct {
				Content string `json:"content"`
				Role    string `json:"role"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		if len(request.Messages) != 3 || request.Messages[0].Role != "system" || request.Messages[1].Role != "system" ||
			!strings.HasPrefix(request.Messages[1].Content, "Current input server time: ") || request.Messages[2].Role != "user" || request.Messages[2].Content != input {
			return nil, errors.New("the model did not receive the complete accepted input")
		}
		observed = true
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
			`{"choices":[{"message":{"content":"已收到完整消息"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1000,"completion_tokens":10}}`,
		))}, nil
	})}

	_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: input})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	snapshot, err := s.Snapshot(ctx, user, conversation.ID, "", "")
	check(t, err)
	messages := snapshot["messages"].([]Message)
	if !observed || len(messages) != 2 || messages[1].Text != "已收到完整消息" {
		t.Fatalf("long input did not reach publication: model invoked=%t, messages=%d", observed, len(messages))
	}
}
