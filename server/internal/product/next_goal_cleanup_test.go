package product

import "testing"

func TestNextGoalFailedOutputCleanupOnPauseAndErase(t *testing.T) {
	ctx, s, user, device := fixture(t)
	task := nextCompletedCalendar(t, s, user, device)
	_, err := s.pool.Exec(ctx, `UPDATE tasks SET review_ready_at=now()-interval '2 days' WHERE id=$1`, task.ID)
	check(t, err)
	goal := nextDueGoal(t, s, user)
	check(t, s.maintainGoals(ctx))
	work(t, ctx, s, "agent-shared", s.GoalReview)
	// A previous maintenance or exhausted publication has already marked this
	// output failed. The lifecycle owner must still clear its encrypted body.
	_, err = s.pool.Exec(ctx, `UPDATE prepared_outputs SET state='failed' WHERE run_id=(SELECT run_id FROM goal_review_windows WHERE goal_id=$1 AND week_no=1)`, goal.ID)
	check(t, err)
	_, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Version: goal.Version, Command: "pause", Key: id()})
	check(t, err)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE run_id=(SELECT run_id FROM goal_review_windows WHERE goal_id=$1 AND week_no=1) AND body IS NOT NULL`, goal.ID) != 0 {
		t.Fatal("paused goal retained failed report body")
	}
	// Account erase also covers a failed non-Goal publication from the original
	// business pipeline, with no new live write or model request.
	_, err = s.pool.Exec(ctx, `UPDATE prepared_outputs SET state='failed',body='synthetic encrypted placeholder'::bytea WHERE run_id=$1`, *task.LatestRun)
	check(t, err)
	check(t, s.auth.DeleteAccount(ctx, user))
	check(t, s.Erase(ctx, user.UserID))
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE user_id=$1 AND body IS NOT NULL`, user.UserID) != 0 {
		t.Fatal("account erase retained failed prepared body")
	}
}
