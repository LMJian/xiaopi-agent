package product

import (
	"encoding/json"
	"slices"
	"testing"
	"time"
)

func TestWeeklySelectedDaysAndTransitions(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	check(t, err)
	for _, tc := range []struct {
		first string
		days  []int
		next  string
	}{
		{"2026-12-04T15:00:00Z", []int{1, 3, 5}, "2026-12-07T15:00:00Z"},
		{"2026-12-08T03:00:00Z", []int{1, 3, 5}, "2026-12-10T03:00:00Z"},
		{"2026-03-01T07:30:00Z", []int{7}, "2026-03-15T06:30:00Z"},
		{"2026-10-25T05:30:00Z", []int{7}, "2026-11-01T05:30:00Z"},
		{"2026-11-01T05:30:00Z", []int{7}, "2026-11-08T06:30:00Z"},
		{"2026-11-01T06:30:00Z", []int{7}, "2026-11-08T06:30:00Z"},
	} {
		first, err := time.Parse(time.RFC3339, tc.first)
		check(t, err)
		in := ScheduleInput{Zone: zone.String(), First: first.UnixMilli(), Recurrence: "weekly", WeekDays: tc.days}
		check(t, in.validate(first.Add(-time.Minute), first.AddDate(0, 1, 0).UnixMilli()))
		if got := nextScheduled(in, zone, first.Add(-time.Hour)); !got.Equal(first) {
			t.Fatalf("explicit first instant changed from %s to %v", tc.first, got)
		}
		next := nextScheduled(in, zone, first.Add(time.Millisecond))
		if next.UTC().Format(time.RFC3339) != tc.next {
			t.Errorf("after %s got %v, want %s", tc.first, next, tc.next)
		}
	}
	monday := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	for _, days := range [][]int{nil, {}, {0, 1}, {1, 8}, {1, 1}, {3, 1}, {3, 5}} {
		in := ScheduleInput{Zone: "UTC", First: monday.UnixMilli(), Recurrence: "weekly", WeekDays: days}
		if in.validate(monday.Add(-time.Minute), monday.AddDate(0, 1, 0).UnixMilli()) == nil {
			t.Errorf("invalid selection accepted: %v", days)
		}
	}
	legacy := ScheduleInput{Zone: "UTC", First: monday.UnixMilli(), Recurrence: "daily"}
	check(t, legacy.validate(monday.Add(-time.Minute), monday.AddDate(0, 1, 0).UnixMilli()))
	legacy.WeekDays = []int{1}
	if legacy.validate(monday.Add(-time.Minute), monday.AddDate(0, 1, 0).UnixMilli()) == nil {
		t.Fatal("week_days must only appear on weekly schedules")
	}
}

func TestWeeklySchedulePersistence(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	date := time.Now().UTC().AddDate(0, 0, 1)
	monday := date.AddDate(0, 0, (8-int(date.Weekday()))%7)
	days := []int{1, 3, 5}
	in := ScheduleInput{Zone: "UTC", First: monday.UnixMilli(), Recurrence: "weekly", WeekDays: days}
	out, err := s.CreateTask(ctx, user, CreateTask{Kind: "scheduled", Goal: "notify", Instruction: "weekly fixture", Device: device.DeviceID,
		Conversation: conv.ID, Expires: monday.AddDate(0, 1, 0).UnixMilli(), Schedule: &in, Key: id()})
	check(t, err)
	task := out["task_id"].(string)
	for _, command := range []string{"pause", "resume", "update"} {
		item, err := s.Task(ctx, user, task)
		check(t, err)
		if item.Schedule == nil || !slices.Equal(item.Schedule.WeekDays, days) || (item.Schedule.Next == nil) != (item.Intent == "paused") {
			t.Fatalf("schedule lost before %s: %+v", command, item.Schedule)
		}
		change := UpdateTask{Command: command, Version: item.Version, Key: id()}
		if command == "update" {
			in.WeekDays = []int{1, 7}
			change.Changes, err = json.Marshal(Object{"schedule": in})
			check(t, err)
		}
		_, err = s.TaskIntent(ctx, user, task, change)
		check(t, err)
	}
	item, err := s.Task(ctx, user, task)
	check(t, err)
	if item.Schedule == nil || item.Schedule.Next == nil || *item.Schedule.Next != in.First || !slices.Equal(in.WeekDays, item.Schedule.WeekDays) {
		t.Fatalf("edited schedule not retained: %+v", item.Schedule)
	}
}

const departureRuleJSON = `{"op":"all","window":{"kind":"completion","time_zone":"UTC"},"conditions":[{"id":"leave","kind":"location.exited","place_ref":"work"}],"emit":{"kind":"once_per_window","on_new_subscription":"future_only"}}`

func TestDepartureRuleValidation(t *testing.T) {
	var r Rule
	check(t, json.Unmarshal([]byte(departureRuleJSON), &r))
	check(t, r.validate())
	r.Conditions[0].Place = "home"
	check(t, r.validate())
	r.Conditions[0].Place = "coordinates"
	if r.validate() == nil {
		t.Fatal("unknown place was accepted")
	}
	r.Conditions[0].Place = "work"
	r.Emit.New = "recheck"
	r.Window.Kind = "local_day"
	if r.validate() == nil {
		t.Fatal("departure must never infer a transition from existing state")
	}
}

func TestDepartureDebounceUsesObservationTime(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	task := acceptanceReminder(t, ctx, s, user, device, conv.ID, departureRuleJSON)
	cfg := acceptanceConfig(t, ctx, s, device)
	acceptanceReceipt(t, ctx, s, device, cfg, 1, "running")
	watch := cfg.Upserts[0].ID
	now := time.Now()
	_, err = s.pool.Exec(ctx, `UPDATE watches SET effective_from=$1 WHERE id=$2`, now.Add(-12*time.Minute), watch)
	check(t, err)
	event := func(at time.Time) DeviceEvent {
		return DeviceEvent{ID: id(), Watch: watch, Revision: cfg.Revision, At: at.UnixMilli(), Window: id(), Data: Object{"matched": true}}
	}
	before := event(now.Add(-13 * time.Minute))
	first := event(now.Add(-10 * time.Minute))
	duplicate := event(now.Add(-time.Millisecond))
	second := event(now)
	outOfOrder := event(now.Add(-time.Minute))
	results, err := s.Ingest(ctx, device, []DeviceEvent{before, first, first, duplicate, second, outOfOrder})
	check(t, err)
	for i, want := range []string{"rejected", "accepted", "duplicate", "accepted", "accepted", "accepted"} {
		if results[i]["status"] != want {
			t.Fatalf("event %d got %+v want %s", i, results[i], want)
		}
	}
	if results[1]["matched_subscriptions"] != int64(1) || results[3]["matched_subscriptions"] != int64(0) ||
		results[4]["matched_subscriptions"] != int64(1) || results[5]["matched_subscriptions"] != int64(0) {
		t.Fatalf("wrong departure deduplication boundary: %+v", results)
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM event_dispatches d JOIN subscriptions s ON d.subscription_id=s.id WHERE s.task_id=$1`, task) != 2 {
		t.Fatal("duplicate device callbacks created extra dispatches")
	}
}

func TestWeeklyAndDepartureToolApprovals(t *testing.T) {
	for _, prompt := range []string{"TEST_REMINDER_WEEKLY", "TEST_REMINDER_LEAVE"} {
		t.Run(prompt, func(t *testing.T) {
			ctx, s, user, _ := fixture(t)
			conv, err := s.CreateConversation(ctx, user, id())
			check(t, err)
			_, err = s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: prompt})
			check(t, err)
			work(t, ctx, s, "agent-shared", s.Main)
			page, err := s.Approvals(ctx, user, "pending", "")
			check(t, err)
			approvals := page["items"].([]Approval)
			if len(approvals) != 1 || approvals[0].Action != "task.create" || acceptanceCount(t, ctx, s, "SELECT count(*) FROM tasks WHERE user_id=$1", user.UserID) != 0 {
				t.Fatal("expected just one pending task proposal")
			}
			decision := Decision{Key: id(), Version: approvals[0].Version, Choice: "allow"}
			for i := 0; i < 2; i++ {
				_, err = s.Decide(ctx, user, approvals[0].ID, decision)
				check(t, err)
			}
			tasks, err := s.Tasks(ctx, user, "", "")
			check(t, err)
			items := tasks["items"].([]Task)
			if len(items) != 1 {
				t.Fatalf("got %d tasks after approval replay", len(items))
			}
			task, err := s.Task(ctx, user, items[0].ID)
			check(t, err)
			if prompt == "TEST_REMINDER_WEEKLY" {
				if task.Schedule == nil || task.Schedule.Recurrence != "weekly" || !slices.Equal(task.Schedule.WeekDays, []int{1, 2, 3, 4, 5, 6, 7}) || task.Rule != nil {
					t.Fatal("weekly selection lost")
				}
			} else if task.Rule == nil || !task.Rule.isDeparture() || task.Rule.Conditions[0].Place != "work" || task.Schedule != nil {
				t.Fatal("expected only a workplace departure rule")
			}
		})
	}
}
