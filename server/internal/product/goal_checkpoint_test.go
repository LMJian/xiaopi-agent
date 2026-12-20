package product

import (
	"context"
	"errors"
	"testing"
	"time"

	"personal-agent/server/internal/fault"
)

func TestNextGoalCheckpointInputRejectsMixedAndOutOfRangeUpdates(t *testing.T) {
	zero, one, five, over := 0, 1, 5, 31
	for _, input := range []UpdateGoal{
		{Command: "set_checkpoint", WeekNo: &one},
		{Command: "set_checkpoint", CheckpointTarget: &one},
		{Command: "set_checkpoint", WeekNo: &zero, CheckpointTarget: &one},
		{Command: "set_checkpoint", WeekNo: &five, CheckpointTarget: &one},
		{Command: "set_checkpoint", WeekNo: &one, CheckpointTarget: &zero},
		{Command: "set_checkpoint", WeekNo: &one, CheckpointTarget: &over},
		{Command: "set_checkpoint", WeekNo: &one, CheckpointTarget: &one, TaskIDs: &[]string{}},
		{Command: "pause", WeekNo: &one, CheckpointTarget: &one},
	} {
		input.Key, input.Version = id(), 1
		if _, err := (&Service{}).UpdateGoal(context.Background(), Session{}, id(), input); !errors.Is(err, fault.Invalid) {
			t.Fatalf("invalid checkpoint accepted: %+v (%v)", input, err)
		}
	}
}

func TestNextGoalCheckpointIsScopedVersionedAndFreezesAtWindowEnd(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	goal, err := s.CreateGoal(ctx, user, CreateGoal{Kind: "weekly_review", Zone: "UTC", Key: id(),
		Progress: &GoalProgressInput{Title: "练习", WeeklyTarget: 3}})
	check(t, err)
	week, target := 1, 30
	in := UpdateGoal{Version: goal.Version, Command: "set_checkpoint", Key: id(), WeekNo: &week, CheckpointTarget: &target}
	goal, err = s.UpdateGoal(ctx, user, goal.ID, in)
	check(t, err)
	goal, err = s.UpdateGoal(ctx, user, goal.ID, in)
	check(t, err)
	if goal.Version != in.Version+1 || goal.Windows[0].CheckpointTarget == nil || *goal.Windows[0].CheckpointTarget != 30 ||
		goal.Windows[1].CheckpointTarget != nil || goal.Progress.WeeklyTarget != 3 {
		t.Fatalf("checkpoint did not stay within its week: %+v", goal.Windows)
	}
	in.Key = id()
	if _, err = s.UpdateGoal(ctx, user, goal.ID, in); !errors.Is(err, fault.Conflict) {
		t.Fatalf("stale edit was not rejected: %v", err)
	}
	_, err = s.pool.Exec(ctx, `UPDATE goal_review_windows SET starts_at=now()-interval '2 days' WHERE goal_id=$1 AND week_no=1`, goal.ID)
	check(t, err)
	at := time.Now().Add(-time.Hour).UnixMilli()
	goal, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Version: goal.Version, Command: "record_progress", Key: id(), OccurredAt: &at})
	check(t, err)
	target, in.Version = 1, goal.Version
	goal, err = s.UpdateGoal(ctx, user, goal.ID, in)
	check(t, err)
	if *goal.Windows[0].CheckpointTarget != 1 || *goal.Windows[0].ProgressCount != 1 {
		t.Fatal("updating a current checkpoint lost progress")
	}
	_, err = s.pool.Exec(ctx, `UPDATE goal_review_windows SET ends_at=now() WHERE goal_id=$1 AND week_no=1`, goal.ID)
	check(t, err)
	in.Key, in.Version = id(), goal.Version
	if _, err = s.UpdateGoal(ctx, user, goal.ID, in); !errors.Is(err, fault.Conflict) {
		t.Fatalf("expired week still editable: %v", err)
	}
}
