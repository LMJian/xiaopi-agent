package product

import (
	"errors"
	"fmt"
	"personal-agent/server/internal/testutil"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/fault"
)

func TestNextTimelineAtomicResultsPublicationAndReceipts(t *testing.T) {
	ctx, s, user, device := fixture(t)
	_, err := s.SaveNotificationToken(ctx, device, NotificationToken{Token: "abababababababababababababababababababababababababababababababab", Environment: "sandbox", AppVersion: "timeline-fixture"})
	check(t, err)
	conversation, _, approval := acceptanceCalendar(t, ctx, s, user)
	page, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	task := page["items"].([]Task)[0]
	first, err := s.TaskTimeline(ctx, user, task.ID, "", "")
	check(t, err)
	if len(first["items"].([]TimelineItem)) != 2 || first["items"].([]TimelineItem)[0].Kind != "task_created" {
		t.Fatal("new task did not start with creation and approval facts")
	}
	command := acceptanceCommand(t, ctx, s, user, device, approval)
	permit, err := s.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
	check(t, err)
	if permit["granted"] != true {
		t.Fatal("missing first device permit")
	}
	result := CommandResult{Operation: command.Operation, Digest: command.Digest, State: "succeeded", Result: Object{"verified": true}, Key: id()}
	remove := acceptanceFault(t, "task_timeline_events", "BEFORE", "INSERT", "NEW.kind='operation_result'")
	_, err = s.Result(ctx, device, command.ID, result)
	if err == nil {
		t.Fatal("timeline fault did not roll back the result transaction")
	}
	acceptanceState(t, ctx, s, user, command.Operation, "executing")
	replay, err := s.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
	check(t, err)
	if replay["granted"] != false {
		t.Fatal("result rollback reissued an external write permit")
	}
	remove()
	_, err = s.Result(ctx, device, command.ID, result)
	check(t, err)
	_, err = s.Result(ctx, device, command.ID, result)
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	publication, err := s.runtime.Claim(ctx, "control")
	check(t, err)
	if publication == nil || publication.Kind != "publish" {
		t.Fatal("missing publication")
	}
	remove = acceptanceFault(t, "task_timeline_events", "BEFORE", "INSERT", "NEW.kind='message_committed'")
	_, err = s.Publish(ctx, *publication)
	if err == nil || acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE role='assistant'`) != 0 {
		t.Fatal("timeline fault left a partial publication")
	}
	remove()
	_, err = s.Publish(ctx, *publication)
	check(t, err)
	check(t, s.runtime.Finish(ctx, *publication, nil, nil))
	work(t, ctx, s, "control", s.Notify)
	task, err = s.Task(ctx, user, task.ID)
	check(t, err)
	if task.Detail.ResultMessage == nil {
		t.Fatal("missing business result link")
	}
	message := *task.Detail.ResultMessage
	for _, stage := range []string{"displayed", "stored", "displayed"} {
		_, err = s.MessageReceipts(ctx, device, []MessageReceipt{{Message: message, Version: 1, Stage: stage, Observed: time.Now().UnixMilli()}})
		check(t, err)
	}
	timeline, err := s.TaskTimeline(ctx, user, task.ID, "", "50")
	check(t, err)
	items := timeline["items"].([]TimelineItem)
	counts := map[string]int{}
	displayed, stored := int64(0), int64(0)
	for i, item := range items {
		if item.Seq != int64(i+1) {
			t.Fatal("timeline sequence contains a gap or duplicate")
		}
		counts[item.Kind]++
		if item.Kind == "client_displayed" {
			displayed = item.Seq
		}
		if item.Kind == "client_stored" {
			stored = item.Seq
		}
	}
	for _, kind := range []string{"task_created", "approval_required", "approval_decided", "operation_started", "operation_result", "attempt_ended", "message_committed", "notification_suppressed", "client_stored", "client_displayed"} {
		if counts[kind] != 1 {
			t.Fatalf("expected one %s fact, got %d", kind, counts[kind])
		}
	}
	if displayed == 0 || stored <= displayed {
		t.Fatal("server order fabricated stored before displayed")
	}
	snapshot, err := s.Snapshot(ctx, user, conversation.ID, "", "")
	check(t, err)
	_, err = s.ClearHistory(ctx, user, conversation.ID, DeleteHistory{Key: id(), Version: snapshot["context_version"].(int64), Through: snapshot["snapshot_seq"].(int64)})
	check(t, err)
	after, err := s.TaskTimeline(ctx, user, task.ID, "", "50")
	check(t, err)
	for _, item := range after["items"].([]TimelineItem) {
		if item.Message != nil {
			t.Fatal("deleted result remained readable through timeline")
		}
	}
}

func TestNextOperationReferencesRequireOccurrenceAssociation(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, _, approval := acceptanceCalendar(t, ctx, s, user)
	page, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	task := page["items"].([]Task)[0]
	_, err = s.Post(ctx, user, conversation.ID, nextContinuation(t, task, "只改标题为“合成新标题”"))
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil {
		t.Fatal("missing continuation")
	}
	_, err = s.pool.Exec(ctx, `UPDATE task_occurrences SET operation_id=NULL WHERE operation_id=$1`, approval.Operation)
	check(t, err)
	args, err := s.revisedCalendarArguments(ctx, *lease, "只改标题为“合成新标题”", time.Now())
	check(t, err)
	if args.valid() {
		t.Fatal("creation source supplied an unassociated operation as the revision baseline")
	}
	timeline, err := s.TaskTimeline(ctx, user, task.ID, "", "50")
	check(t, err)
	before := timeline["last_seq"]
	for _, item := range timeline["items"].([]TimelineItem) {
		if item.Operation != nil {
			t.Fatal("timeline exposed an operation without an occurrence association")
		}
	}
	_, err = withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, user); err != nil {
			return false, err
		}
		return true, appendTaskEvent(ctx, tx, user.UserID, task.ID, taskEvent{Key: id(), Kind: "operation_result", Operation: approval.Operation})
	})
	if !errors.Is(err, fault.Conflict) {
		t.Fatal("timeline accepted an operation without an occurrence association")
	}
	_, err = withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, user); err != nil {
			return false, err
		}
		return true, appendOperationTaskEvent(ctx, tx, user.UserID, approval.Operation, taskEvent{Key: id(), Kind: "operation_result"})
	})
	check(t, err)
	after, err := s.TaskTimeline(ctx, user, task.ID, "", "50")
	check(t, err)
	if after["last_seq"] != before {
		t.Fatal("operation event was attributed through its creation source")
	}
	_, err = s.pool.Exec(ctx, `UPDATE tool_operations SET state='executing' WHERE id=$1`, approval.Operation)
	check(t, err)
	current, err := s.Task(ctx, user, task.ID)
	check(t, err)
	_, err = s.TaskIntent(ctx, user, task.ID, UpdateTask{Key: id(), Command: "pause", Version: current.Version})
	check(t, err)
	acceptanceState(t, ctx, s, user, approval.Operation, "executing")
}

func TestNextTimelinePaginationAndBatchDedup(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	task := acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
	before, err := s.TaskTimeline(ctx, user, task, "", "")
	check(t, err)
	if len(before["items"].([]TimelineItem)) != 1 || before["items"].([]TimelineItem)[0].Kind != "task_created" {
		t.Fatal("current task creation was not recorded atomically")
	}
	_, err = withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
		entries := []timelineEntry{}
		for i := 0; i < 61; i++ {
			entries = append(entries, timelineEntry{Task: task, Event: taskEvent{Key: fmt.Sprintf("fixture:%d", i), Kind: "task_updated", Reason: "user_request"}})
		}
		entries = append(entries, entries[0])
		return true, appendTaskEvents(ctx, tx, user.UserID, entries)
	})
	check(t, err)
	one, err := s.TaskTimeline(ctx, user, task, "", "50")
	check(t, err)
	first := one["items"].([]TimelineItem)
	if len(first) != 50 || first[0].Kind != "task_created" || one["last_seq"] != int64(62) {
		t.Fatal("current/batch duplicate numbering is incorrect")
	}
	next := *one["next_after_seq"].(*int64)
	two, err := s.TaskTimeline(ctx, user, task, strconv.FormatInt(next, 10), "20")
	check(t, err)
	second := two["items"].([]TimelineItem)
	if len(second) != 12 || second[0].Seq != 51 || second[11].Seq != 62 {
		t.Fatal("pagination skipped or repeated facts")
	}
	_, err = s.TaskTimeline(ctx, user, task, "-1", "")
	if status, _, _ := fault.Public(err); status != 400 {
		t.Fatal("invalid cursor did not return 400")
	}
	_, err = s.TaskTimeline(ctx, user, task, "", "51")
	if status, _, _ := fault.Public(err); status != 400 {
		t.Fatal("oversized page did not return 400")
	}
	otherEmail := id() + "@example.invalid"
	_, err = testutil.CreateAccount(ctx, s.auth.Pool, otherEmail)
	check(t, err)
	login, err := testutil.SignIn(ctx, s.auth.Pool, otherEmail)
	check(t, err)
	other, err := s.auth.Authenticate(ctx, login["access_token"].(string))
	check(t, err)
	_, err = s.TaskTimeline(ctx, other, task, "", "")
	if !errors.Is(err, fault.NotFound) {
		t.Fatal("foreign timeline was visible")
	}
}

func TestNextTimelineMaintenanceAndRuntimeExpiry(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	_, accepted, approval := acceptanceCalendar(t, ctx, s, user)
	page, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	task := page["items"].([]Task)[0]
	_, err = s.pool.Exec(ctx, `UPDATE runs SET deadline=now()-interval '1 second' WHERE id=$1`, accepted.RunID)
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE tasks SET expires_at=now()-interval '1 second' WHERE id=$1`, task.ID)
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE tool_operations SET expires_at=now()-interval '1 second' WHERE id=$1`, approval.Operation)
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE approvals SET expires_at=now()-interval '1 second' WHERE id=$1`, approval.ID)
	check(t, err)
	check(t, s.runtime.Sweep(ctx))
	check(t, s.maintain(ctx))
	check(t, s.runtime.Sweep(ctx))
	check(t, s.maintain(ctx))
	timeline, err := s.TaskTimeline(ctx, user, task.ID, "", "50")
	check(t, err)
	counts := map[string]int{}
	for _, item := range timeline["items"].([]TimelineItem) {
		counts[item.Kind]++
	}
	if counts["attempt_ended"] != 1 || counts["task_expired"] != 1 || counts["operation_result"] != 1 || counts["approval_decided"] != 1 {
		t.Fatal("maintenance replay duplicated or missed terminal facts")
	}
}
