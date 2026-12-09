package product

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/jobs"
)

const goalProfile = "weekly-review-v1"

type boundGoalWindow struct {
	goal, conversation, goalState, zone, state string
	week                                       int
	goalVersion, boundVersion                  int64
	start, end, due, deadline, runDeadline     time.Time
	run                                        *string
	evidence                                   []byte
}

func lockGoalWindow(ctx context.Context, tx pgx.Tx, owner, goal string, week int) (boundGoalWindow, error) {
	var w boundGoalWindow
	if err := tx.QueryRow(ctx, `SELECT id::text,conversation_id::text,state,version,time_zone FROM goals WHERE user_id=$1 AND id=$2 FOR UPDATE`, owner, goal).Scan(&w.goal, &w.conversation, &w.goalState, &w.goalVersion, &w.zone); err != nil {
		return w, err
	}
	err := tx.QueryRow(ctx, `SELECT week_no,state,starts_at,ends_at,due_at,deadline,run_id::text,COALESCE(run_goal_version,0),evidence_digest,COALESCE((SELECT deadline FROM runs WHERE id=run_id),deadline) FROM goal_review_windows WHERE user_id=$1 AND goal_id=$2 AND week_no=$3 FOR UPDATE`, owner, goal, week).Scan(&w.week, &w.state, &w.start, &w.end, &w.due, &w.deadline, &w.run, &w.boundVersion, &w.evidence, &w.runDeadline)
	return w, err
}
func goalTerminal(state string) bool {
	return state == "reported" || state == "silent" || state == "failed" || state == "skipped"
}

// Called under user_control by Maintenance and Runtime's terminal callback.
// A pending Job remains the recovery owner. No terminal window is ever rebound.
func (s *Service) reconcileGoal(ctx context.Context, tx pgx.Tx, owner, goal, endingRun, endingState string) error {
	var state string
	var version int64
	if err := tx.QueryRow(ctx, `SELECT state,version FROM goals WHERE user_id=$1 AND id=$2 FOR UPDATE`, owner, goal).Scan(&state, &version); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT week_no FROM goal_review_windows WHERE user_id=$1 AND goal_id=$2 AND state IN ('scheduled','running','prepared') ORDER BY week_no FOR UPDATE`, owner, goal)
	if err != nil {
		return err
	}
	weeks, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return err
	}
	for _, week := range weeks {
		w, err := lockGoalWindow(ctx, tx, owner, goal, week)
		if err != nil {
			return err
		}
		var now time.Time
		if err = tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
			return err
		}
		closed, reason := "", ""
		if !w.deadline.After(now) {
			closed, reason = "skipped", "window_deadline"
		} else if state != "active" {
			if w.state != "scheduled" || !w.due.After(now) {
				closed, reason = "skipped", "authorization_changed"
			}
		} else if w.state != "scheduled" {
			if w.boundVersion != version {
				closed, reason = "skipped", "authorization_changed"
			} else if w.run == nil {
				closed, reason = "failed", "invalid_binding"
			} else {
				var runState string
				var effective bool
				err = tx.QueryRow(ctx, `SELECT r.state,EXISTS(SELECT 1 FROM jobs j WHERE j.user_id=r.user_id AND (j.run_id=r.id OR j.kind='publish' AND j.payload->>'run_id'=r.id::text) AND j.deadline>now() AND (j.state='queued' AND j.attempt<j.max_attempts OR j.state='leased' AND (j.lease_until>now() OR j.attempt<j.max_attempts))) FROM runs r WHERE r.id=$1 AND r.user_id=$2`, *w.run, owner).Scan(&runState, &effective)
				if err != nil {
					return err
				}
				if *w.run == endingRun && (endingState == "failed" || endingState == "canceled") {
					runState = endingState
					effective = false
				}
				if !w.runDeadline.After(now) {
					closed, reason = "failed", "run_deadline"
				} else if runState == "failed" || runState == "canceled" || !effective {
					closed, reason = "failed", "job_exhausted"
				}
			}
		}
		if closed != "" {
			if err = s.closeGoalWindow(ctx, tx, owner, goal, week, closed, reason); err != nil {
				return err
			}
		}
	}
	return completeGoal(ctx, tx, owner, goal)
}
func (s *Service) reconcileGoalRun(ctx context.Context, tx pgx.Tx, owner, run, state string) error {
	var goal string
	err := tx.QueryRow(ctx, `SELECT goal_id::text FROM goal_review_windows WHERE user_id=$1 AND run_id=$2`, owner, run).Scan(&goal)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.reconcileGoal(ctx, tx, owner, goal, run, state)
}
func (s *Service) maintainGoals(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT g.user_id::text,g.id::text FROM goals g JOIN users u ON u.id=g.user_id WHERE u.active AND g.state IN ('active','paused') AND EXISTS(SELECT 1 FROM goal_review_windows w WHERE w.goal_id=g.id AND w.state IN ('scheduled','running','prepared') AND w.due_at<=now()) ORDER BY (SELECT min(due_at) FROM goal_review_windows WHERE goal_id=g.id AND state IN ('scheduled','running','prepared')),g.id LIMIT 12`)
	if err != nil {
		return err
	}
	type target struct{ owner, goal string }
	targets, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (target, error) {
		var t target
		err := row.Scan(&t.owner, &t.goal)
		return t, err
	})
	if err != nil {
		return err
	}
	var failures []error
	for _, target := range targets {
		_, err = withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
			epoch, err := auth.Lock(ctx, tx, target.owner, true)
			if err != nil {
				return false, err
			}
			if err = s.reconcileGoal(ctx, tx, target.owner, target.goal, "", ""); err != nil {
				return false, err
			}
			var week int
			err = tx.QueryRow(ctx, `SELECT w.week_no FROM goal_review_windows w JOIN goals g ON g.id=w.goal_id WHERE w.user_id=$1 AND w.goal_id=$2 AND g.state='active' AND w.state='scheduled' AND w.due_at<=now() AND w.deadline>now() AND NOT EXISTS(SELECT 1 FROM goal_review_windows active WHERE active.goal_id=g.id AND active.state IN ('running','prepared')) ORDER BY w.week_no LIMIT 1 FOR UPDATE OF w`, target.owner, target.goal).Scan(&week)
			if errors.Is(err, pgx.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			w, err := lockGoalWindow(ctx, tx, target.owner, target.goal, week)
			if err != nil {
				return false, err
			}
			var now time.Time
			if err = tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
				return false, err
			}
			deadline := now.Add(5 * time.Minute)
			if w.deadline.Before(deadline) {
				deadline = w.deadline
			}
			run, err := s.runtime.CreateTx(ctx, tx, target.owner, epoch, agent.Spec{Aggregate: fmt.Sprintf("goal:%s:%d", target.goal, week), Profile: goalProfile, Deadline: deadline, MaxSteps: 1, MaxCost: 1})
			if err != nil {
				return false, err
			}
			if _, err = tx.Exec(ctx, `INSERT INTO conversation_runs(run_id,user_id,conversation_id,context_version,memory_epoch) SELECT $1,c.user_id,c.id,c.context_version,u.memory_epoch FROM conversations c JOIN user_control u ON u.user_id=c.user_id WHERE c.user_id=$2 AND c.id=$3`, run, target.owner, w.conversation); err != nil {
				return false, err
			}
			_, err = tx.Exec(ctx, `UPDATE goal_review_windows SET state='running',run_id=$4,run_goal_version=$5 WHERE user_id=$1 AND goal_id=$2 AND week_no=$3`, target.owner, target.goal, week, run, w.goalVersion)
			return true, err
		})
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}
func (s *Service) GoalReview(ctx context.Context, l jobs.Lease) ([]byte, error) {
	ctx = jobs.WithObservation(ctx, l)
	err := s.runtime.FinishWith(ctx, l, nil, nil, func(tx pgx.Tx) error {
		var goal string
		var week int
		if err := tx.QueryRow(ctx, `SELECT goal_id::text,week_no FROM goal_review_windows WHERE user_id=$1 AND run_id=$2`, l.UserID, l.RunID).Scan(&goal, &week); err != nil {
			return err
		}
		w, err := lockGoalWindow(ctx, tx, l.UserID, goal, week)
		if err != nil {
			return err
		}
		if goalTerminal(w.state) || w.state == "prepared" {
			return nil
		}
		var now time.Time
		if err = tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
			return err
		}
		if w.goalState != "active" || w.boundVersion != w.goalVersion || !w.deadline.After(now) {
			_, err = tx.Exec(ctx, `UPDATE goal_review_windows SET state='skipped',reason='authorization_changed' WHERE goal_id=$1 AND week_no=$2`, goal, week)
			return err
		}
		evidence, err := selectGoalEvidence(ctx, tx, l.UserID, w.start, w.end)
		if err != nil {
			return err
		}
		recap, err := goalProgressRecap(ctx, tx, l.UserID, goal, week)
		if err != nil {
			return err
		}
		if len(evidence) == 0 && recap == "" {
			if _, err = tx.Exec(ctx, `UPDATE goal_review_windows SET state='silent',reason='no_updates' WHERE goal_id=$1 AND week_no=$2`, goal, week); err != nil {
				return err
			}
			return completeGoal(ctx, tx, l.UserID, goal)
		}
		report := goalReport(week, w.zone, evidence)
		if recap != "" {
			report += "\n" + recap
		}
		encrypted, err := s.seal(l.UserID, w.conversation, "prepared:"+l.RunID, []byte(report))
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO prepared_outputs(run_id,user_id,body,state,deadline) VALUES($1,$2,$3,'pending',$4)`, l.RunID, l.UserID, encrypted, l.Deadline); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, `UPDATE goal_review_windows SET state='prepared',evidence_digest=$3 WHERE goal_id=$1 AND week_no=$2`, goal, week, digest(Object{"tasks": evidence, "progress": recap})); err != nil {
			return err
		}
		return job(ctx, tx, l.UserID, "publish", "publish:"+l.RunID, Object{"run_id": l.RunID}, l.Deadline)
	})
	if err == nil {
		return nil, agent.ErrSuspended
	}
	if errors.Is(err, agent.ErrStale) {
		return nil, err
	}
	// A lost COMMIT reply is read back before any requeue. The original binding
	// and prepared output are the source of truth, including after process restart.
	var state string
	readErr := s.pool.QueryRow(ctx, `SELECT state FROM goal_review_windows WHERE user_id=$1 AND run_id=$2`, l.UserID, l.RunID).Scan(&state)
	if readErr != nil {
		return nil, agent.ErrStale
	}
	if state != "running" {
		return nil, agent.ErrSuspended
	}
	if goalTemporary(err) && l.Attempt < 3 {
		if retryErr := s.runtime.RetryWith(ctx, l, time.Second, nil); retryErr != nil {
			return nil, retryErr
		}
		return nil, agent.ErrSuspended
	}
	// Finish routes permanent/exhausted failure through the same reconciler.
	return nil, err
}
func goalTemporary(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "40001" || pg.Code == "40P01" || strings.HasPrefix(pg.Code, "08")
	}
	var network net.Error
	return errors.As(err, &network) && (network.Timeout() || network.Temporary()) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || pgconn.SafeToRetry(err)
}

// Publication uses the immutable Run binding and repeats the exact selector
// under the same user lock as result feedback and source deletion.
func (s *Service) goalPublication(ctx context.Context, tx pgx.Tx, owner, run string) (bool, error) {
	var goal string
	var week int
	err := tx.QueryRow(ctx, `SELECT goal_id::text,week_no FROM goal_review_windows WHERE user_id=$1 AND run_id=$2`, owner, run).Scan(&goal, &week)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	w, err := lockGoalWindow(ctx, tx, owner, goal, week)
	if err != nil {
		return false, err
	}
	if w.state != "prepared" {
		return false, nil
	}
	var now time.Time
	if err = tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return false, err
	}
	reason := ""
	if !w.deadline.After(now) {
		reason = "window_deadline"
	} else if w.goalState != "active" || w.boundVersion != w.goalVersion {
		reason = "authorization_changed"
	} else {
		evidence, err := selectGoalEvidence(ctx, tx, owner, w.start, w.end)
		if err != nil {
			return false, err
		}
		recap, err := goalProgressRecap(ctx, tx, owner, goal, week)
		if err != nil {
			return false, err
		}
		if !bytes.Equal(digest(Object{"tasks": evidence, "progress": recap}), w.evidence) {
			reason = "source_changed"
		}
	}
	if reason != "" {
		if err = s.closeGoalWindow(ctx, tx, owner, goal, week, "skipped", reason); err != nil {
			return false, err
		}
		return false, completeGoal(ctx, tx, owner, goal)
	}
	return true, nil
}
func (s *Service) reportGoalWindow(ctx context.Context, tx pgx.Tx, owner, run, message string) error {
	var goal string
	err := tx.QueryRow(ctx, `UPDATE goal_review_windows SET state='reported',message_id=$3 WHERE user_id=$1 AND run_id=$2 AND state='prepared' RETURNING goal_id::text`, owner, run, message).Scan(&goal)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return completeGoal(ctx, tx, owner, goal)
}
