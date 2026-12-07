package product

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/agent"
)

func nextCompletedCalendar(t *testing.T, s *Service, user, device Session) Task {
	t.Helper()
	ctx := t.Context()
	_, _, approval := acceptanceCalendar(t, ctx, s, user)
	command := acceptanceCommand(t, ctx, s, user, device, approval)
	permit, err := s.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
	check(t, err)
	if permit["granted"] != true {
		t.Fatal("calendar execution permit missing")
	}
	_, err = s.Result(ctx, device, command.ID, CommandResult{Operation: command.Operation, Digest: command.Digest, State: "succeeded", Result: Object{"verified": true}, Key: id()})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	page, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	for _, task := range page["items"].([]Task) {
		if task.OperationID != nil && *task.OperationID == command.Operation {
			return task
		}
	}
	t.Fatal("completed Task missing")
	return Task{}
}
func nextDueGoal(t *testing.T, s *Service, user Session) Goal {
	t.Helper()
	ctx := t.Context()
	goal, err := s.CreateGoal(ctx, user, CreateGoal{Kind: "weekly_review", Zone: "Asia/Shanghai", Key: id()})
	check(t, err)
	// Synthetic fixture clock. Production windows are immutable after creation.
	_, err = s.pool.Exec(ctx, `UPDATE goal_review_windows SET starts_at=now()-interval '8 days',ends_at=now()-interval '1 day',due_at=now()-interval '1 hour',deadline=now()+interval '47 hours' WHERE goal_id=$1 AND week_no=1`, goal.ID)
	check(t, err)
	return goal
}
func TestNextGoalPublicationFactsAndReplay(t *testing.T) {
	ctx, s, user, device := fixture(t)
	task := nextCompletedCalendar(t, s, user, device)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM tasks WHERE id=$1 AND review_ready_at IS NOT NULL AND review_ready_message_id IS NOT NULL`, task.ID) != 1 {
		t.Fatal("qualified first business publication was not stamped")
	}
	_, err := s.pool.Exec(ctx, `UPDATE tasks SET review_ready_at=now()-interval '2 days' WHERE id=$1`, task.ID)
	check(t, err)
	goal := nextDueGoal(t, s, user)
	before := acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps`)
	check(t, s.maintainGoals(ctx))
	check(t, s.maintainGoals(ctx))
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil || lease.Profile != goalProfile {
		t.Fatal("goal was not classified as background")
	}
	if reserved, err := s.runtime.Claim(ctx, "agent-interactive"); err != nil || reserved != nil {
		t.Fatal("goal occupied interactive reservation")
	}
	if !lease.Deadline.Before(time.Now().Add(5 * time.Minute)) {
		t.Fatal("goal deadline extended")
	}
	_, err = s.GoalReview(ctx, *lease)
	if !errors.Is(err, agent.ErrSuspended) {
		t.Fatalf("goal compute %v", err)
	}
	goal, err = s.Goal(ctx, user, goal.ID)
	check(t, err)
	if goal.Windows[0].State != "prepared" {
		t.Fatal("report not prepared")
	}
	publication, err := s.runtime.Claim(ctx, "control")
	check(t, err)
	if publication == nil {
		t.Fatal("missing goal publication")
	}
	remove := acceptanceFault(t, "prepared_outputs", "BEFORE", "UPDATE", "NEW.state='committed'")
	_, err = s.Publish(ctx, *publication)
	if err == nil {
		t.Fatal("injected publication did not roll back")
	}
	remove()
	restarted := New(s.pool, s.auth, s.runtime, s.key)
	_, err = restarted.Publish(ctx, *publication)
	check(t, err)
	_, err = restarted.Publish(ctx, *publication)
	check(t, err)
	check(t, s.runtime.Finish(ctx, *publication, nil, nil))
	goal, err = s.Goal(ctx, user, goal.ID)
	check(t, err)
	if goal.Windows[0].State != "reported" || goal.Reported != 1 || goal.Closed != 1 || goal.Windows[0].Message == nil {
		t.Fatal("goal progress did not follow message commit")
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1`, lease.RunID) != 1 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps`) != before || acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations`) != 1 {
		t.Fatal("goal replay created a model request or external write")
	}
	var ready time.Time
	check(t, s.pool.QueryRow(ctx, `SELECT review_ready_at FROM tasks WHERE id=$1`, task.ID).Scan(&ready))
	if ready.After(time.Now().Add(-time.Hour)) {
		t.Fatal("goal report rewrote first completion fact")
	}
}
func TestNextGoalChangedOperationAndSourceSuppress(t *testing.T) {
	for _, change := range []string{"dispute", "version", "source", "pause"} {
		t.Run(change, func(t *testing.T) {
			ctx, s, user, device := fixture(t)
			task := nextCompletedCalendar(t, s, user, device)
			_, err := s.pool.Exec(ctx, `UPDATE tasks SET review_ready_at=now()-interval '2 days' WHERE id=$1`, task.ID)
			check(t, err)
			goal := nextDueGoal(t, s, user)
			check(t, s.maintainGoals(ctx))
			work(t, ctx, s, "agent-shared", s.GoalReview)
			switch change {
			case "dispute":
				_, err = s.pool.Exec(ctx, `UPDATE tool_operations SET disputed=true,version=version+1 WHERE id=$1`, *task.OperationID)
			case "version":
				_, err = s.pool.Exec(ctx, `UPDATE tool_operations SET version=version+1 WHERE id=$1`, *task.OperationID)
			case "source":
				_, err = s.pool.Exec(ctx, `UPDATE messages SET body=NULL WHERE id=(SELECT review_ready_message_id FROM tasks WHERE id=$1)`, task.ID)
			case "pause":
				_, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Version: goal.Version, Command: "pause", Key: id()})
			}
			check(t, err)
			if change != "pause" {
				work(t, ctx, s, "control", s.Publish)
			}
			goal, err = s.Goal(ctx, user, goal.ID)
			check(t, err)
			if goal.Windows[0].State != "skipped" || goal.Reported != 0 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE state='pending'`) != 0 {
				t.Fatal("stale goal evidence published or stayed occupied")
			}
		})
	}
}
func TestNextGoalSilentCompletionAndDeadlineRecovery(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	goal := nextDueGoal(t, s, user)
	// Exercise four due periods using the fixture clock, preserving stored ordering.
	for week := 1; week <= 4; week++ {
		_, err := s.pool.Exec(ctx, `UPDATE goal_review_windows SET starts_at=now()-interval '8 days',ends_at=now()-interval '1 day',due_at=now()-interval '1 hour',deadline=now()+interval '47 hours' WHERE goal_id=$1 AND week_no=$2`, goal.ID, week)
		check(t, err)
		check(t, s.maintainGoals(ctx))
		work(t, ctx, s, "agent-shared", s.GoalReview)
	}
	goal, err := s.Goal(ctx, user, goal.ID)
	check(t, err)
	if goal.State != "completed" || goal.Closed != 4 || goal.Reported != 0 || goal.Version != 2 {
		t.Fatal("silent weeks did not finish/release authorization")
	}
	second := nextDueGoal(t, s, user)
	check(t, s.maintainGoals(ctx))
	var run string
	check(t, s.pool.QueryRow(ctx, `SELECT run_id::text FROM goal_review_windows WHERE goal_id=$1 AND week_no=1`, second.ID).Scan(&run))
	_, err = s.pool.Exec(ctx, `UPDATE runs SET deadline=now()-interval '1 second' WHERE id=$1`, run)
	check(t, err)
	check(t, s.runtime.Sweep(ctx))
	check(t, s.maintainGoals(ctx))
	second, err = s.Goal(ctx, user, second.ID)
	check(t, err)
	if second.Windows[0].State != "failed" {
		t.Fatal("earlier Run deadline did not close running window")
	}
	_, err = s.pool.Exec(ctx, `UPDATE goal_review_windows SET starts_at=now()-interval '10 days',ends_at=now()-interval '3 days',due_at=now()-interval '49 hours',deadline=now()-interval '1 hour' WHERE goal_id=$1 AND week_no=2`, second.ID)
	check(t, err)
	check(t, s.maintainGoals(ctx))
	second, err = s.Goal(ctx, user, second.ID)
	check(t, err)
	if second.Windows[1].State != "skipped" {
		t.Fatal("window deadline did not take priority")
	}
}
func TestNextGoalEvidenceLimitAndEligibility(t *testing.T) {
	ctx, s, user, device := fixture(t)
	task := nextCompletedCalendar(t, s, user, device)
	// Many completed Tasks with no qualified occurrence/result must not consume
	// LIMIT 21 before the eligibility predicate.
	for i := 0; i < 30; i++ {
		_, err := s.pool.Exec(ctx, `INSERT INTO tasks(id,user_id,conversation_id,creation_operation_id,kind,goal_kind,lifecycle_state,expires_at,review_ready_at,review_ready_message_id) SELECT $1,user_id,conversation_id,$2,kind,goal_kind,'completed',expires_at,now()-interval '2 days',review_ready_message_id FROM tasks WHERE id=$3`, id(), id(), task.ID)
		check(t, err)
	}
	var evidence []goalEvidence
	_, err := withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
		var err error
		evidence, err = selectGoalEvidence(ctx, tx, user.UserID, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		return true, err
	})
	check(t, err)
	if len(evidence) != 1 || evidence[0].Task != task.ID {
		t.Fatal("unqualified facts consumed selector page")
	}
	// Add 20 qualified notification projections directly to this disposable DB.
	// The selector still executes its real joins and LIMIT, with no device calls.
	writesBefore := acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations`)
	for i := 0; i < 20; i++ {
		run, budget, taskID, occurrence, message := id(), id(), id(), id(), id()
		_, err = s.pool.Exec(ctx, `INSERT INTO budgets(id,user_id,max_steps,max_cost) VALUES($1,$2,1,1)`, budget, user.UserID)
		check(t, err)
		_, err = s.pool.Exec(ctx, `INSERT INTO runs(id,user_id,budget_id,aggregate_key,profile,state,auth_epoch,deadline) SELECT $1,$2,$3,$4,'event-v1','succeeded',auth_epoch,now()+interval '1 hour' FROM user_control WHERE user_id=$2`, run, user.UserID, budget, "synthetic:"+run)
		check(t, err)
		_, err = s.pool.Exec(ctx, `INSERT INTO tasks(id,user_id,conversation_id,creation_operation_id,kind,goal_kind,lifecycle_state,expires_at) VALUES($1,$2,$3,$4,'event','notify','completed',now()+interval '1 hour')`, taskID, user.UserID, task.Conversation, id())
		check(t, err)
		_, err = s.pool.Exec(ctx, `INSERT INTO task_occurrences(id,user_id,task_id,trigger_key,trigger_version,window_key,state,run_id,deadline) VALUES($1,$2,$3,'synthetic',1,'one','succeeded',$4,now()+interval '1 hour')`, occurrence, user.UserID, taskID, run)
		check(t, err)
		_, err = s.pool.Exec(ctx, `INSERT INTO conversation_runs(run_id,user_id,conversation_id,context_version,occurrence_id) VALUES($1,$2,$3,0,$4)`, run, user.UserID, task.Conversation, occurrence)
		check(t, err)
		cipher, err := s.seal(user.UserID, task.Conversation, "message:"+message, []byte("Synthetic completed reminder"))
		check(t, err)
		_, err = s.pool.Exec(ctx, `INSERT INTO messages(id,user_id,conversation_id,role,source_run_id,seq,body) VALUES($1,$2,$3,'assistant',$4,10000+$5,$6)`, message, user.UserID, task.Conversation, run, i, cipher)
		check(t, err)
		_, err = s.pool.Exec(ctx, `UPDATE tasks SET review_ready_at=now(),review_ready_message_id=$2 WHERE id=$1`, taskID, message)
		check(t, err)
	}
	_, err = withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
		var err error
		evidence, err = selectGoalEvidence(ctx, tx, user.UserID, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
		return true, err
	})
	check(t, err)
	if len(evidence) != 21 {
		t.Fatal("actual evidence selector did not return bounded 21 rows")
	}
	report := goalReport(1, "Asia/Shanghai", evidence)
	if !strings.Contains(report, "超过20项") || strings.Contains(report, "21.") {
		t.Fatal("goal template displayed more than 20 facts")
	}
	t.Logf("NEXT_GOAL_METRICS %s", mustGoalJSON(Object{"max_evidence_rows": len(evidence), "external_writes": acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations`) - writesBefore}))

}
func mustGoalJSON(v any) string { data, _ := json.Marshal(v); return string(data) }
func TestNextGoalTemporaryRetrySameJobAndExhaustion(t *testing.T) {
	ctx, s, user, device := fixture(t)
	task := nextCompletedCalendar(t, s, user, device)
	_, err := s.pool.Exec(ctx, `UPDATE tasks SET review_ready_at=now()-interval '2 days' WHERE id=$1`, task.ID)
	check(t, err)
	goal := nextDueGoal(t, s, user)
	check(t, s.maintainGoals(ctx))
	conn, err := pgx.Connect(context.Background(), os.Getenv("TEST_FIXTURE_ADMIN_DATABASE_URL"))
	check(t, err)
	defer conn.Close(context.Background())
	_, err = conn.Exec(ctx, `CREATE FUNCTION next_goal_retry() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic serialization' USING ERRCODE='40001'; END $$;CREATE TRIGGER next_goal_retry BEFORE INSERT ON prepared_outputs FOR EACH ROW EXECUTE FUNCTION next_goal_retry()`)
	check(t, err)
	defer conn.Exec(context.Background(), `DROP TRIGGER next_goal_retry ON prepared_outputs;DROP FUNCTION next_goal_retry()`)
	job, run := "", ""
	for attempt := 1; attempt <= 3; attempt++ {
		lease, err := s.runtime.Claim(ctx, "agent-shared")
		check(t, err)
		if lease == nil {
			t.Fatal("retry job missing")
		}
		if attempt == 1 {
			job, run = lease.JobID, lease.RunID
		}
		if lease.JobID != job || lease.RunID != run || lease.Attempt != attempt {
			t.Fatal("retry replaced original binding")
		}
		_, err = s.GoalReview(ctx, *lease)
		if attempt < 3 {
			if !errors.Is(err, agent.ErrSuspended) {
				t.Fatalf("transient compute was not requeued %v", err)
			}
			time.Sleep(1050 * time.Millisecond)
		} else {
			if err == nil || errors.Is(err, agent.ErrSuspended) {
				t.Fatal("exhausted compute was requeued")
			}
			check(t, s.runtime.Finish(ctx, *lease, nil, err))
		}
	}
	goal, err = s.Goal(ctx, user, goal.ID)
	check(t, err)
	if goal.Windows[0].State != "failed" || acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs`) != 1 {
		t.Fatal("exhausted goal stayed bound or left pending output")
	}
	t.Logf("NEXT_GOAL_RETRY_METRICS %s", mustGoalJSON(Object{"max_job_claims": acceptanceCount(t, ctx, s, `SELECT attempt FROM jobs WHERE id=$1`, job)}))
}
