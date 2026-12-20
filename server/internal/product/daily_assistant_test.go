package product

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
	"personal-agent/server/internal/testutil"
)

func TestScheduleWallTimeDSTAndWeekdays(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	check(t, err)
	for _, item := range []struct {
		name, first, from, want, recurrence string
	}{
		{"spring gap", "2026-03-07T07:30:00Z", "2026-03-08T05:00:00Z", "2026-03-09T06:30:00Z", "daily"},
		{"first occurrence in fall overlap", "2026-10-31T05:30:00Z", "2026-11-01T04:00:00Z", "2026-11-01T05:30:00Z", "daily"},
		{"no second occurrence in fall overlap", "2026-10-31T05:30:00Z", "2026-11-01T06:00:00Z", "2026-11-02T06:30:00Z", "daily"},
		{"skip weekend", "2026-12-04T15:00:00Z", "2026-12-04T15:00:01Z", "2026-12-07T15:00:00Z", "weekdays"},
	} {
		t.Run(item.name, func(t *testing.T) {
			first, err := time.Parse(time.RFC3339, item.first)
			check(t, err)
			from, err := time.Parse(time.RFC3339, item.from)
			check(t, err)
			got := nextScheduled(ScheduleInput{First: first.UnixMilli(), Recurrence: item.recurrence}, zone, from)
			if got.UTC().Format(time.RFC3339) != item.want {
				t.Fatalf("got %v, want %s", got.UTC(), item.want)
			}
		})
	}
}

func TestDailyAssistantSchedulesRecoverAndRespectIntent(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	add := func(recurrence string) (string, CreateTask) {
		t.Helper()
		in := CreateTask{Kind: "scheduled", Goal: "notify", Instruction: "合成提醒",
			Conversation: conv.ID, Device: device.DeviceID, Expires: time.Now().Add(72 * time.Hour).UnixMilli(),
			Schedule: &ScheduleInput{Zone: "Asia/Shanghai", First: time.Now().Add(2 * time.Minute).UnixMilli(), Recurrence: recurrence}, Key: id()}
		out, err := s.CreateTask(ctx, user, in)
		check(t, err)
		return out["task_id"].(string), in
	}
	due := func(task string, delay time.Duration) {
		t.Helper()
		at := time.Now().Add(-delay)
		_, err := s.pool.Exec(ctx, `UPDATE task_schedules SET first_fire_at=$2,next_fire_at=$2 WHERE task_id=$1`, task, at)
		check(t, err)
	}
	once, in := add("once")
	item, err := s.Task(ctx, user, once)
	check(t, err)
	if item.Schedule == nil || item.Schedule.Next == nil || item.Detail.Stage != "waiting_schedule" {
		t.Fatalf("expected next time projected for pending reminder: %+v", item)
	}
	due(once, time.Minute)
	check(t, s.maintainSchedules(ctx))
	check(t, s.maintainSchedules(ctx))
	work(t, ctx, s, "agent-shared", s.EventRun)
	work(t, ctx, s, "control", s.Publish)
	check(t, s.maintainSchedules(ctx))
	replay, err := s.CreateTask(ctx, user, in)
	check(t, err)
	if replay["task_id"] != once {
		t.Fatal("request replay created another reminder")
	}
	item, err = s.Task(ctx, user, once)
	check(t, err)
	if item.Lifecycle != "completed" || item.Schedule.Next != nil ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1 AND state='succeeded'`, once) != 1 {
		t.Fatal("one scheduled instant must produce one result")
	}
	missed, _ := add("once")
	due(missed, time.Hour)
	check(t, s.maintainSchedules(ctx))
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1`, missed) != 0 {
		t.Fatal("a missed time outside the recovery window fired")
	}

	daily, _ := add("daily")
	due(daily, time.Minute)
	check(t, s.maintainSchedules(ctx))
	work(t, ctx, s, "agent-shared", s.EventRun)
	work(t, ctx, s, "control", s.Publish)
	item, err = s.Task(ctx, user, daily)
	check(t, err)
	if item.Lifecycle != "open" || item.Schedule.Next == nil || *item.Schedule.Next <= time.Now().UnixMilli() {
		t.Fatalf("recurring reminder lost the next instant: %+v", item.Schedule)
	}
	oldVersion := item.Version
	_, err = s.TaskIntent(ctx, user, daily, UpdateTask{Version: oldVersion, Command: "pause", Key: id()})
	check(t, err)
	item, err = s.Task(ctx, user, daily)
	check(t, err)
	if item.Intent != "paused" || item.Schedule.Next != nil {
		t.Fatal("paused reminder still has a scheduled instant")
	}
	_, err = s.TaskIntent(ctx, user, daily, UpdateTask{Version: item.Version, Command: "resume", Key: id()})
	check(t, err)
	item, err = s.Task(ctx, user, daily)
	check(t, err)
	next := time.Now().Add(3 * time.Minute).UnixMilli()
	change, err := json.Marshal(Object{"schedule": ScheduleInput{Zone: "UTC", First: next, Recurrence: "once"}})
	check(t, err)
	_, err = s.TaskIntent(ctx, user, daily, UpdateTask{Version: item.Version, Command: "update", Changes: change, Key: id()})
	check(t, err)
	item, err = s.Task(ctx, user, daily)
	check(t, err)
	if item.Schedule.First != next || item.Schedule.Recurrence != "once" || item.Schedule.Next == nil || *item.Schedule.Next != next {
		t.Fatalf("schedule edit did not rebase its future occurrence: %+v", item.Schedule)
	}
	_, err = s.TaskIntent(ctx, user, daily, UpdateTask{Version: oldVersion, Command: "cancel", Key: id()})
	if !errors.Is(err, fault.Conflict) {
		t.Fatalf("stale edit must fail: %v", err)
	}
	_, err = s.TaskIntent(ctx, user, daily, UpdateTask{Version: item.Version, Command: "cancel", Key: id()})
	check(t, err)
	check(t, s.maintainSchedules(ctx))
	item, err = s.Task(ctx, user, daily)
	check(t, err)
	if item.Intent != "canceled" || item.Schedule.Next != nil {
		t.Fatal("canceled reminder still has a scheduled instant")
	}
}

func TestDailyAssistantHealthCompletionKeepsFutureOccurrences(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	workout := acceptanceReminder(t, ctx, s, user, device, conv.ID, `{"op":"all","window":{"kind":"completion","time_zone":"UTC"},"conditions":[{"id":"workout","kind":"health.workout.completed","activity":"running"}],"emit":{"kind":"once_per_window","on_new_subscription":"future_only"}}`)
	sleep := acceptanceReminder(t, ctx, s, user, device, conv.ID, `{"op":"all","window":{"kind":"local_day","time_zone":"UTC"},"conditions":[{"id":"sleep","kind":"health.sleep.completed"}],"emit":{"kind":"once_per_window","on_new_subscription":"future_only"}}`)
	cfg := acceptanceConfig(t, ctx, s, device)
	acceptanceReceipt(t, ctx, s, device, cfg, 1, "running")
	var watch, sleepWatch string
	for _, spec := range cfg.Upserts {
		if spec.Rule.Conditions[0].Kind == "health.workout.completed" {
			watch = spec.ID
		} else {
			sleepWatch = spec.ID
		}
	}
	now := time.Now()
	match := DeviceEvent{ID: id(), Watch: watch, Revision: cfg.Revision, At: now.UnixMilli(), Window: id(), Data: Object{"matched": true}}
	historical := match
	historical.ID, historical.At = id(), now.Add(-time.Hour).UnixMilli()
	overShare := match
	overShare.ID, overShare.Data = id(), Object{"matched": true, "sample": 1}
	next := match
	next.ID, next.Window = id(), id()
	sleepEvent := DeviceEvent{ID: id(), Watch: sleepWatch, Revision: cfg.Revision, At: now.UnixMilli(),
		Window: now.UTC().Format("2006-01-02"), Data: Object{"matched": true}}
	items, err := s.Ingest(ctx, device, []DeviceEvent{historical, overShare, match, match, next, sleepEvent})
	check(t, err)
	want := []string{"rejected", "rejected", "accepted", "duplicate", "accepted", "accepted"}
	for i, item := range items {
		if item["status"] != want[i] {
			t.Fatalf("event %d: got %#v, want %s", i, item, want[i])
		}
	}
	for range 6 {
		check(t, s.maintainDispatches(ctx))
		dispatched := false
		work(t, ctx, s, "control", func(ctx context.Context, lease jobs.Lease) ([]byte, error) {
			switch lease.Kind {
			case "dispatch":
				dispatched = true
				return s.Dispatch(ctx, lease)
			case "publish":
				return s.Publish(ctx, lease)
			default:
				t.Fatalf("unexpected control job %q", lease.Kind)
				return nil, nil
			}
		})
		if dispatched {
			work(t, ctx, s, "agent-shared", s.EventRun)
		}
	}
	reissued := sleepEvent
	reissued.ID = id()
	reports, err := s.Ingest(ctx, device, []DeviceEvent{reissued})
	check(t, err)
	if reports[0]["status"] != "accepted" || reports[0]["matched_subscriptions"] != int64(0) {
		t.Fatalf("a new transport ID reissued an already published waking day: %#v", reports[0])
	}
	current, err := s.Task(ctx, user, sleep)
	check(t, err)
	if current.Detail.DeviceTrigger == nil || current.Detail.DeviceTrigger.State != "published" {
		t.Fatal("the repeated sample hid the successful reminder")
	}

	for task, count := range map[string]int{workout: 2, sleep: 1} {
		item, err := s.Task(ctx, user, task)
		check(t, err)
		if item.Lifecycle != "open" ||
			acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1 AND state='succeeded'`, task) != count {
			t.Fatalf("task %s did not retain recurring delivery", task)
		}
	}
}

func TestNextGoalProgressTracksLinkedAndManualSources(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	goal, err := s.CreateGoal(ctx, user, CreateGoal{Kind: "weekly_review", Zone: "UTC", Key: id(),
		Progress: &GoalProgressInput{Title: "完成练习", WeeklyTarget: 3}})
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE goal_review_windows SET starts_at=now()-interval '1 day' WHERE goal_id=$1 AND week_no=1`, goal.ID)
	check(t, err)
	task := acceptanceReminder(t, ctx, s, user, device, conv.ID, acceptanceStepRule)
	tasks := []string{task}
	goal, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Version: goal.Version, Command: "set_tasks", TaskIDs: &tasks, Key: id()})
	check(t, err)
	if len(goal.Progress.LinkedTasks) != 1 || goal.Progress.Title != "完成练习" {
		t.Fatalf("goal metadata was lost: %+v", goal.Progress)
	}
	at := time.Now().Add(-time.Second).UnixMilli()
	in := UpdateGoal{Version: goal.Version, Command: "record_progress", OccurredAt: &at, Key: id()}
	goal, err = s.UpdateGoal(ctx, user, goal.ID, in)
	check(t, err)
	_, err = s.UpdateGoal(ctx, user, goal.ID, in)
	check(t, err)
	cfg := acceptanceConfig(t, ctx, s, device)
	acceptanceReceipt(t, ctx, s, device, cfg, 1, "running")
	now := time.Now().UTC()
	match := DeviceEvent{ID: id(), Watch: cfg.Upserts[0].ID, Revision: cfg.Revision, At: now.UnixMilli(),
		Window: now.Format("2006-01-02"), Data: Object{"matched": true}}
	_, err = s.Ingest(ctx, device, []DeviceEvent{match})
	check(t, err)
	work(t, ctx, s, "control", s.Dispatch)
	work(t, ctx, s, "agent-shared", s.EventRun)
	work(t, ctx, s, "control", s.Publish)
	goal, err = s.Goal(ctx, user, goal.ID)
	check(t, err)
	first := goal.Windows[0]
	if first.ProgressCount == nil || *first.ProgressCount != 2 ||
		(*first.ProgressEntries)[0].Source != "manual" || (*first.ProgressEntries)[1].Task == nil ||
		*(*first.ProgressEntries)[1].Task != task || (*first.ProgressEntries)[1].TaskResultKind != "reminder_published" {
		t.Fatalf("unexpected goal sources: %+v", first.ProgressEntries)
	}
	address := id() + "@example.invalid"
	_, err = testutil.CreateAccount(ctx, s.pool, address)
	check(t, err)
	login, err := testutil.SignIn(ctx, s.pool, address)
	check(t, err)
	other, err := s.auth.Authenticate(ctx, login["access_token"].(string))
	check(t, err)
	_, err = s.Goal(ctx, other, goal.ID)
	if !errors.Is(err, fault.NotFound) {
		t.Fatalf("another account can see goal entries: %v", err)
	}
}

func TestDailyAssistantTimedRetryUsesOriginalOccurrence(t *testing.T) {
	for _, mode := range []string{"compute", "publish"} {
		t.Run(mode, func(t *testing.T) {
			ctx, s, user, device := fixture(t)
			conversation, err := s.CreateConversation(ctx, user, id())
			check(t, err)
			created, err := s.CreateTask(ctx, user, CreateTask{
				Kind: "scheduled", Goal: "notify", Instruction: "合成恢复提醒",
				Conversation: conversation.ID, Device: device.DeviceID, Expires: time.Now().Add(time.Hour).UnixMilli(),
				Schedule: &ScheduleInput{Zone: "UTC", First: time.Now().Add(time.Minute).UnixMilli(), Recurrence: "once"}, Key: id(),
			})
			check(t, err)
			task := created["task_id"].(string)
			_, err = s.pool.Exec(ctx, `UPDATE task_schedules SET first_fire_at=now()-interval '1 second',
			  next_fire_at=now()-interval '1 second' WHERE task_id=$1`, task)
			check(t, err)
			check(t, s.maintainSchedules(ctx))
			if mode == "compute" {
				lease, err := s.runtime.Claim(ctx, "agent-shared")
				check(t, err)
				if lease == nil {
					t.Fatal("missing reminder computation")
				}
				check(t, s.runtime.Finish(ctx, *lease, nil, errors.New("synthetic computation interruption")))
			} else {
				work(t, ctx, s, "agent-shared", s.EventRun)
				work(t, ctx, s, "control", func(ctx context.Context, lease jobs.Lease) ([]byte, error) {
					_, err := s.pool.Exec(ctx, `UPDATE prepared_outputs SET state='failed' WHERE run_id=(
					  SELECT active_run_id FROM tasks WHERE id=$1)`, task)
					return nil, err
				})
			}
			check(t, s.maintain(ctx))
			item, err := s.Task(ctx, user, task)
			check(t, err)
			if item.Occurrence == nil {
				t.Fatal("missing failed occurrence")
			}
			occurrence := *item.Occurrence
			in := RetryTask{Version: item.Version, Mode: mode, Key: id()}
			_, err = s.RetryTask(ctx, user, task, occurrence, in)
			check(t, err)
			_, err = s.RetryTask(ctx, user, task, occurrence, in)
			check(t, err)
			if mode == "compute" {
				work(t, ctx, s, "agent-shared", s.EventRun)
			}
			work(t, ctx, s, "control", s.Publish)
			item, err = s.Task(ctx, user, task)
			check(t, err)
			if item.Lifecycle != "completed" || *item.Occurrence != occurrence ||
				acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1`, task) != 1 ||
				acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE conversation_id=$1 AND role='assistant'`, conversation.ID) != 1 {
				t.Fatal("retry did not restore the original reminder exactly once")
			}
		})
	}
}

func TestDailyAssistantPartialScheduleFailurePreservesIndependentReminder(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	create := func() string {
		t.Helper()
		out, err := s.CreateTask(ctx, user, CreateTask{
			Kind: "scheduled", Goal: "notify", Instruction: "合成提醒",
			Conversation: conversation.ID, Device: device.DeviceID, Expires: time.Now().Add(time.Hour).UnixMilli(),
			Schedule: &ScheduleInput{Zone: "UTC", First: time.Now().Add(time.Minute).UnixMilli(), Recurrence: "once"}, Key: id(),
		})
		check(t, err)
		return out["task_id"].(string)
	}
	failed, ready := create(), create()
	_, err = s.pool.Exec(ctx, `UPDATE task_schedules SET first_fire_at=now()-interval '1 second',
	  next_fire_at=now()-interval '1 second' WHERE user_id=$1`, user.UserID)
	check(t, err)
	removeFailure := acceptanceFault(t, "task_schedules", "BEFORE", "UPDATE", "OLD.task_id='"+failed+"'::uuid")
	if err = s.maintainSchedules(ctx); err == nil {
		t.Fatal("storage failure was treated as an empty due lookup")
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1`, failed) != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_schedules WHERE task_id=$1 AND next_fire_at IS NOT NULL`, failed) != 1 {
		t.Fatal("failing reminder did not retain its due instant")
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1`, ready) != 1 {
		t.Fatal("one failed schedule dropped the independent reminder")
	}
	removeFailure()
	check(t, s.maintainSchedules(ctx))
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1`, failed) != 1 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences WHERE task_id=$1`, ready) != 1 {
		t.Fatal("retry did not preserve exactly one occurrence for each reminder")
	}
}

func TestDailyAssistantTriggerProjectionFollowsRetriedOccurrence(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	task := acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
	cfg := acceptanceConfig(t, ctx, s, device)
	acceptanceReceipt(t, ctx, s, device, cfg, 1, "running")
	now := time.Now().UTC()
	match := DeviceEvent{ID: id(), Watch: cfg.Upserts[0].ID, Revision: cfg.Revision, At: now.UnixMilli(),
		Window: now.Format("2006-01-02"), Data: Object{"matched": true}}
	_, err = s.Ingest(ctx, device, []DeviceEvent{match})
	check(t, err)
	work(t, ctx, s, "control", s.Dispatch)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil {
		t.Fatal("missing device reminder computation")
	}
	check(t, s.runtime.Finish(ctx, *lease, nil, errors.New("synthetic first computation failure")))
	check(t, s.maintain(ctx))
	first, err := s.Task(ctx, user, task)
	check(t, err)
	if first.Occurrence == nil || first.Detail.DeviceTrigger == nil || first.Detail.DeviceTrigger.State != "failed" {
		t.Fatal("initial event computation failure is missing")
	}
	_, err = s.RetryTask(ctx, user, task, *first.Occurrence, RetryTask{Version: first.Version, Mode: "compute", Key: id()})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.EventRun)
	work(t, ctx, s, "control", s.Publish)
	recovered, err := s.Task(ctx, user, task)
	check(t, err)
	trigger := recovered.Detail.DeviceTrigger
	if trigger == nil || trigger.State != "published" || trigger.EventID != match.ID ||
		trigger.DispatchID != first.Detail.DeviceTrigger.DispatchID || recovered.Lifecycle != "completed" {
		t.Fatalf("original trigger did not reflect its recovered run: %+v", trigger)
	}
}

func TestNextGoalReminderDraftRespectsWithdrawal(t *testing.T) {
	ctx, s, user, device := fixture(t)
	goal, err := s.CreateGoal(ctx, user, CreateGoal{Kind: "weekly_review", Zone: "UTC", Key: id(),
		Progress: &GoalProgressInput{Title: "练习", WeeklyTarget: 3}})
	check(t, err)
	in := CreateTask{
		SuggestedBy: &ReminderGoal{ID: goal.ID, Version: goal.Version},
		Kind:        "scheduled", Goal: "notify", Instruction: "练习",
		Conversation: goal.Conversation, Device: device.DeviceID, Expires: time.Now().Add(time.Hour).UnixMilli(),
		Schedule: &ScheduleInput{Zone: "UTC", First: time.Now().Add(time.Minute).UnixMilli(), Recurrence: "once"}, Key: id(),
	}
	created, err := s.CreateTask(ctx, user, in)
	check(t, err)
	_, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Key: id(), Version: goal.Version, Command: "cancel"})
	check(t, err)
	replay, err := s.CreateTask(ctx, user, in)
	check(t, err)
	if replay["task_id"] != created["task_id"] {
		t.Fatal("accepted reminder was duplicated")
	}
	in.Key = id()
	if _, err = s.CreateTask(ctx, user, in); !errors.Is(err, fault.Conflict) {
		t.Fatalf("canceled goal accepted a late reminder: %v", err)
	}
}
