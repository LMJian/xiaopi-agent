package product

import (
	"testing"
	"time"
)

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
