package product

import (
	"testing"
	"time"
)

func TestNextGoalConfirmedCalendarDoesNotBackfillLaterLinks(t *testing.T) {
	ctx, s, user, device := fixture(t)
	_, _, approval := acceptanceCalendar(t, ctx, s, user)
	command := acceptanceCommand(t, ctx, s, user, device, approval)
	permit, err := s.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
	check(t, err)
	if permit["granted"] != true {
		t.Fatal("first write not permitted")
	}
	// The phone saved the event offline. The user confirmed it before the phone reconnected.
	_, err = s.pool.Exec(ctx, `UPDATE tool_operations SET expires_at=now()-interval '1 second' WHERE id=$1`, command.Operation)
	check(t, err)
	check(t, s.maintain(ctx))
	op := acceptanceState(t, ctx, s, user, command.Operation, "unknown")
	confirmed, err := s.Resolve(ctx, user, op.ID, Resolution{Version: op.Version, Decision: "confirmed_done", Note: "已核对", Key: id()})
	check(t, err)
	page, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	task := page["items"].([]Task)[0]
	if task.Lifecycle != "completed" {
		t.Fatal("confirmation did not complete the task")
	}
	goal, err := s.CreateGoal(ctx, user, CreateGoal{Kind: "weekly_review", Zone: "UTC", Key: id(),
		Progress: &GoalProgressInput{Title: "练习", WeeklyTarget: 3}})
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE goal_review_windows SET starts_at=now()-interval '1 day' WHERE goal_id=$1 AND week_no=1`, goal.ID)
	check(t, err)
	_, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Version: goal.Version, Command: "set_tasks", TaskIDs: &[]string{task.ID}, Key: id()})
	check(t, err)
	late, err := s.Result(ctx, device, command.ID, CommandResult{Operation: op.ID, Digest: command.Digest,
		State: "succeeded", Result: Object{"verified": true}, Key: id()})
	check(t, err)
	if late.Version != confirmed.Version || late.State != "succeeded" || late.Disputed {
		t.Fatal("matching receipt changed a confirmed result")
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM goal_progress_entries WHERE goal_id=$1`, goal.ID) != 0 {
		t.Fatal("late receipt counted an event confirmed before the goal was linked")
	}
}

func TestNextTaskLateVerifiedResultPublicationAfterExpiry(t *testing.T) {
	ctx, s, user, device := fixture(t)
	_, _, approval := acceptanceCalendar(t, ctx, s, user)
	command := acceptanceCommand(t, ctx, s, user, device, approval)
	permit, err := s.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
	check(t, err)
	if permit["granted"] != true {
		t.Fatal("first write not permitted")
	}
	page, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	task := page["items"].([]Task)[0]
	expiry := time.Now().Add(-time.Second).Truncate(time.Millisecond)
	_, err = s.pool.Exec(ctx, `UPDATE tasks SET expires_at=$2 WHERE id=$1`, task.ID, expiry)
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE runs SET deadline=$2 WHERE id=$1`, *task.LatestRun, expiry)
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE tool_operations SET expires_at=$2 WHERE id=$1`, command.Operation, expiry)
	check(t, err)
	check(t, s.runtime.Sweep(ctx))
	check(t, s.maintain(ctx))
	_, err = s.Result(ctx, device, command.ID, CommandResult{Operation: command.Operation, Digest: command.Digest, State: "succeeded", Result: Object{"verified": true}, Key: id()})
	check(t, err)
	task, err = s.Task(ctx, user, task.ID)
	check(t, err)
	if task.Detail.Stage != "publication_failed" || task.LatestRun == nil || task.Occurrence == nil {
		t.Fatal("late verified result lost publication action")
	}
	_, err = s.RetryTask(ctx, user, task.ID, *task.Occurrence, RetryTask{Version: task.Version, Mode: "publish", Key: id()})
	check(t, err)
	work(t, ctx, s, "control", s.Publish)
	task, err = s.Task(ctx, user, task.ID)
	check(t, err)
	if task.Detail.ResultMessage == nil || task.Detail.Stage != "completed" || task.ExpiresAt != expiry.UnixMilli() {
		t.Fatal("verified original result did not publish or changed execution deadline")
	}
	again, err := s.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
	check(t, err)
	duplicateWrites := 0
	if again["granted"] == true {
		duplicateWrites++
	}
	t.Logf("NEXT_DUPLICATE_METRICS {\"external_writes\":%d}", duplicateWrites)
	if again["granted"] != false || acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations`) != 1 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'`, *task.LatestRun) != 1 {
		t.Fatal("publication retry duplicated execution or message")
	}
}
