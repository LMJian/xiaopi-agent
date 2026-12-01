package product

import (
	"errors"
	"testing"
	"time"

	"personal-agent/server/internal/fault"
)

func TestNextGoalCalendarWindowsAndDST(t *testing.T) {
	for _, date := range []string{"2026-03-01T12:00:00Z", "2026-10-25T12:00:00Z", "2026-06-01T00:00:00Z"} {
		now, err := time.Parse(time.RFC3339, date)
		check(t, err)
		for _, zone := range []string{"America/New_York", "Europe/Berlin", "Asia/Shanghai"} {
			windows, err := goalWindows(now, zone)
			check(t, err)
			location, err := time.LoadLocation(zone)
			check(t, err)
			if len(windows) != 4 {
				t.Fatal("four windows required")
			}
			for i, w := range windows {
				start, end, due := time.UnixMilli(w.Starts).In(location), time.UnixMilli(w.Ends).In(location), time.UnixMilli(w.Due).In(location)
				if !start.After(now) || start.Weekday() != time.Monday || start.Hour() != 0 || end.Weekday() != time.Monday || end.Hour() != 0 || due.Hour() != 9 || w.Deadline-w.Due != int64((48*time.Hour)/time.Millisecond) {
					t.Fatalf("invalid local boundary %s %+v", zone, w)
				}
				if !start.AddDate(0, 0, 7).Equal(end) || i > 0 && windows[i-1].Ends != w.Starts {
					t.Fatal("DST/calendar window gap")
				}
			}
		}
	}
	for _, zone := range []string{"", "Local", "Invalid/Zone"} {
		if _, err := goalWindows(time.Now(), zone); err == nil {
			t.Fatal("invalid IANA zone accepted")
		}
	}
}
func TestNextGoalCommandsAuthorizationAndProgress(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	in := CreateGoal{Kind: "weekly_review", Zone: "America/New_York", Key: id()}
	goal, err := s.CreateGoal(ctx, user, in)
	check(t, err)
	if goal.State != "active" || goal.Version != 1 || len(goal.Windows) != 4 || goal.Closed != 0 || goal.Reported != 0 {
		t.Fatal("incorrect new goal")
	}
	replay, err := s.CreateGoal(ctx, user, in)
	check(t, err)
	if replay.ID != goal.ID || acceptanceCount(t, ctx, s, `SELECT count(*) FROM goal_review_windows`) != 4 {
		t.Fatal("duplicate goal windows")
	}
	_, err = s.CreateGoal(ctx, user, CreateGoal{Kind: "weekly_review", Zone: "UTC", Key: id()})
	if !errors.Is(err, fault.Conflict) {
		t.Fatal("second unfinished goal accepted")
	}
	changed := in
	changed.Zone = "UTC"
	_, err = s.CreateGoal(ctx, user, changed)
	if !errors.Is(err, fault.Conflict) {
		t.Fatal("same key different input accepted")
	}
	// Advance only one fixture window to due, keeping the other three in the future.
	_, err = s.pool.Exec(ctx, `UPDATE goal_review_windows SET starts_at=now()-interval '8 days',ends_at=now()-interval '1 day',due_at=now()-interval '1 hour',deadline=now()+interval '47 hours' WHERE goal_id=$1 AND week_no=1`, goal.ID)
	check(t, err)
	pause := UpdateGoal{Version: goal.Version, Command: "pause", Key: id()}
	goal, err = s.UpdateGoal(ctx, user, goal.ID, pause)
	check(t, err)
	if goal.State != "paused" || goal.Closed != 1 || goal.Windows[0].State != "skipped" || goal.Windows[1].State != "scheduled" {
		t.Fatal("pause skipped future windows or kept due window")
	}
	replay, err = s.CreateGoal(ctx, user, in)
	check(t, err)
	if replay.State != "paused" {
		t.Fatal("create replay did not return current projection")
	}
	_, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Version: 1, Command: "resume", Key: id()})
	if !errors.Is(err, fault.Conflict) {
		t.Fatal("stale version accepted")
	}
	goal, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Version: goal.Version, Command: "resume", Key: id()})
	check(t, err)
	replay, err = s.UpdateGoal(ctx, user, goal.ID, pause)
	check(t, err)
	if replay.State != "active" || replay.Version != goal.Version {
		t.Fatal("idempotent replay advanced state")
	}
	goal, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Version: goal.Version, Command: "cancel", Key: id()})
	check(t, err)
	if goal.State != "canceled" || goal.Closed != 4 || goal.Reported != 0 {
		t.Fatal("cancel did not retain terminal authorization state")
	}
	_, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Version: goal.Version, Command: "resume", Key: id()})
	if !errors.Is(err, fault.Conflict) {
		t.Fatal("canceled goal resumed")
	}
	_, err = s.Goal(ctx, user, id())
	if !errors.Is(err, fault.NotFound) {
		t.Fatal("missing goal exposed")
	}
	page, err := s.Goals(ctx, user, "")
	check(t, err)
	if len(page["items"].([]Goal)) != 1 {
		t.Fatal("goal list missing")
	}
	_, err = s.CreateGoal(ctx, user, CreateGoal{Kind: "weekly_review", Zone: "UTC", Key: id()})
	check(t, err)
}
