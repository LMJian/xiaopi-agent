package product

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/fault"
)

type GoalWindow struct {
	Week             int                  `json:"week_no"`
	Starts           int64                `json:"starts_at_ms"`
	Ends             int64                `json:"ends_at_ms"`
	Due              int64                `json:"due_at_ms"`
	Deadline         int64                `json:"deadline_ms"`
	State            string               `json:"state"`
	Reason           *string              `json:"reason"`
	Message          *string              `json:"result_message_id"`
	ProgressCount    *int                 `json:"progress_count,omitempty"`
	CheckpointTarget *int                 `json:"checkpoint_target,omitempty"`
	ProgressEntries  *[]GoalProgressEntry `json:"progress_entries,omitempty"`
}
type Goal struct {
	ID           string        `json:"goal_id"`
	Kind         string        `json:"kind"`
	State        string        `json:"state"`
	Version      int64         `json:"version"`
	Zone         string        `json:"time_zone"`
	Conversation string        `json:"conversation_id"`
	Closed       int           `json:"closed_weeks"`
	Reported     int           `json:"reported_weeks"`
	Windows      []GoalWindow  `json:"windows,omitempty"`
	Progress     *GoalProgress `json:"progress,omitempty"`
}
type CreateGoal struct {
	Kind     string             `json:"kind"`
	Zone     string             `json:"time_zone"`
	Key      string             `json:"idempotency_key"`
	Progress *GoalProgressInput `json:"progress,omitempty"`
}
type UpdateGoal struct {
	Version          int64     `json:"expected_version"`
	Command          string    `json:"command"`
	Key              string    `json:"idempotency_key"`
	TaskIDs          *[]string `json:"task_ids,omitempty"`
	OccurredAt       *int64    `json:"occurred_at_ms,omitempty"`
	WeekNo           *int      `json:"week_no,omitempty"`
	CheckpointTarget *int      `json:"checkpoint_target,omitempty"`
}

// Calculate boundaries in the selected local calendar, then freeze UTC instants.
func goalWindows(now time.Time, zone string) ([]GoalWindow, error) {
	location, err := time.LoadLocation(zone)
	if err != nil || zone == "Local" || zone == "" {
		return nil, fault.New(400, "invalid_time_zone")
	}
	local := now.In(location)
	days := (8 - int(local.Weekday())) % 7
	if days == 0 {
		days = 7
	}
	start := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, location).AddDate(0, 0, days)
	windows := make([]GoalWindow, 0, 4)
	for week := 1; week <= 4; week++ {
		end := start.AddDate(0, 0, 7)
		due := time.Date(end.Year(), end.Month(), end.Day(), 9, 0, 0, 0, location)
		windows = append(windows, GoalWindow{Week: week, Starts: start.UnixMilli(), Ends: end.UnixMilli(), Due: due.UnixMilli(), Deadline: due.Add(48 * time.Hour).UnixMilli(), State: "scheduled"})
		start = end
	}
	return windows, nil
}

type goalReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

const goalColumns = `g.id::text,g.kind,g.state,g.version,g.time_zone,g.conversation_id::text,
 (SELECT count(*) FROM goal_review_windows w WHERE w.goal_id=g.id AND w.state IN ('reported','silent','failed','skipped')),
 (SELECT count(*) FROM goal_review_windows w WHERE w.goal_id=g.id AND w.state='reported')`

func (s *Service) readGoal(ctx context.Context, db goalReader, owner, goal string) (Goal, error) {
	var out Goal
	err := db.QueryRow(ctx, `SELECT `+goalColumns+` FROM goals g WHERE g.user_id=$1 AND g.id=$2`, owner, goal).Scan(&out.ID, &out.Kind, &out.State, &out.Version, &out.Zone, &out.Conversation, &out.Closed, &out.Reported)
	if err != nil {
		return out, notFound(err)
	}
	rows, err := db.Query(ctx, `SELECT week_no,(extract(epoch FROM starts_at)*1000)::bigint,(extract(epoch FROM ends_at)*1000)::bigint,(extract(epoch FROM due_at)*1000)::bigint,(extract(epoch FROM deadline)*1000)::bigint,state,reason,message_id::text,checkpoint_target FROM goal_review_windows WHERE user_id=$1 AND goal_id=$2 ORDER BY week_no`, owner, goal)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.Windows = []GoalWindow{}
	for rows.Next() {
		var w GoalWindow
		if err = rows.Scan(&w.Week, &w.Starts, &w.Ends, &w.Due, &w.Deadline, &w.State, &w.Reason, &w.Message, &w.CheckpointTarget); err != nil {
			return out, err
		}
		out.Windows = append(out.Windows, w)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return out, err
	}
	return out, s.readGoalProgress(ctx, db, owner, &out)
}
func (s *Service) CreateGoal(ctx context.Context, p Session, in CreateGoal) (Goal, error) {
	if in.Kind != "weekly_review" || !isID(in.Key) {
		return Goal{}, fault.Invalid
	}
	windows, err := goalWindows(time.Now(), in.Zone)
	if err != nil {
		return Goal{}, err
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Goal, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return Goal{}, err
		}
		if previous, ok, err := commandReplay(ctx, tx, p.UserID, "goal-create", in.Key, in); err != nil || ok {
			if err != nil {
				return Goal{}, err
			}
			return s.readGoal(ctx, tx, p.UserID, previous["goal_id"].(string))
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM goals WHERE user_id=$1 AND state IN ('active','paused'))`, p.UserID).Scan(&exists); err != nil {
			return Goal{}, err
		}
		if exists {
			return Goal{}, fault.Conflict
		}
		var now time.Time
		if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
			return Goal{}, err
		}
		windows, err = goalWindows(now, in.Zone)
		if err != nil {
			return Goal{}, err
		}
		goal, conversation := id(), id()
		if _, err := tx.Exec(ctx, `INSERT INTO conversations(id,user_id) VALUES($1,$2)`, conversation, p.UserID); err != nil {
			return Goal{}, err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO goals(id,user_id,conversation_id,kind,state,time_zone) VALUES($1,$2,$3,'weekly_review','active',$4)`, goal, p.UserID, conversation, in.Zone); err != nil {
			return Goal{}, err
		}
		for _, w := range windows {
			if _, err := tx.Exec(ctx, `INSERT INTO goal_review_windows(goal_id,user_id,week_no,starts_at,ends_at,due_at,deadline) VALUES($1,$2,$3,$4,$5,$6,$7)`, goal, p.UserID, w.Week, time.UnixMilli(w.Starts), time.UnixMilli(w.Ends), time.UnixMilli(w.Due), time.UnixMilli(w.Deadline)); err != nil {
				return Goal{}, err
			}
		}
		if in.Progress != nil {
			if err := s.addGoalProgress(ctx, tx, p.UserID, goal, *in.Progress); err != nil {
				return Goal{}, err
			}
		}
		if err := saveCommand(ctx, tx, p.UserID, "goal-create", in.Key, in, Object{"goal_id": goal}); err != nil {
			return Goal{}, err
		}
		return s.readGoal(ctx, tx, p.UserID, goal)
	})
}
func (s *Service) Goals(ctx context.Context, p Session, cursor string) (Object, error) {
	if cursor != "" && !isID(cursor) {
		return nil, fault.Invalid
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = checkReadSession(ctx, tx, p); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT `+goalColumns+` FROM goals g WHERE g.user_id=$1 AND (NULLIF($2,'') IS NULL OR (g.created_at,g.id)<(SELECT created_at,id FROM goals WHERE user_id=$1 AND id=NULLIF($2,'')::uuid)) ORDER BY g.created_at DESC,g.id DESC LIMIT 33`, p.UserID, cursor)
	if err != nil {
		return nil, err
	}
	items := []Goal{}
	for rows.Next() {
		var g Goal
		if err = rows.Scan(&g.ID, &g.Kind, &g.State, &g.Version, &g.Zone, &g.Conversation, &g.Closed, &g.Reported); err != nil {
			rows.Close()
			return nil, err
		}
		items = append(items, g)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	out := Object{"items": items}
	if len(items) > 32 {
		out["items"] = items[:32]
		out["next_cursor"] = items[31].ID
	}
	return out, tx.Commit(ctx)
}
func (s *Service) Goal(ctx context.Context, p Session, goal string) (Goal, error) {
	if !isID(goal) {
		return Goal{}, fault.NotFound
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Goal{}, err
	}
	defer tx.Rollback(ctx)
	if err = checkReadSession(ctx, tx, p); err != nil {
		return Goal{}, err
	}
	out, err := s.readGoal(ctx, tx, p.UserID, goal)
	if err != nil {
		return Goal{}, err
	}
	return out, tx.Commit(ctx)
}
func (s *Service) UpdateGoal(ctx context.Context, p Session, goal string, in UpdateGoal) (Goal, error) {
	if !isID(goal) || !isID(in.Key) || in.Version < 1 {
		return Goal{}, fault.Invalid
	}
	next := map[string]string{"pause": "paused", "resume": "active", "cancel": "canceled"}[in.Command]
	checkpoint := in.Command == "set_checkpoint"
	progressCommand := in.Command == "set_tasks" || in.Command == "record_progress" || checkpoint
	if (next == "" && !progressCommand) || (in.Command == "set_tasks") != (in.TaskIDs != nil) ||
		checkpoint != (in.WeekNo != nil) || checkpoint != (in.CheckpointTarget != nil) ||
		checkpoint && (*in.WeekNo < 1 || *in.WeekNo > 4 || *in.CheckpointTarget < 1 || *in.CheckpointTarget > goalProgressLimit) ||
		(in.Command == "record_progress") != (in.OccurredAt != nil) || (in.OccurredAt != nil && *in.OccurredAt < 1) {
		return Goal{}, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Goal, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return Goal{}, err
		}
		scope := "goal-update:" + goal
		if _, ok, err := commandReplay(ctx, tx, p.UserID, scope, in.Key, in); err != nil || ok {
			if err != nil {
				return Goal{}, err
			}
			return s.readGoal(ctx, tx, p.UserID, goal)
		}
		var state string
		var version int64
		err := tx.QueryRow(ctx, `SELECT state,version FROM goals WHERE user_id=$1 AND id=$2 FOR UPDATE`, p.UserID, goal).Scan(&state, &version)
		if err != nil {
			return Goal{}, notFound(err)
		}
		if version != in.Version || state == "completed" || state == "canceled" || in.Command == "pause" && state != "active" || in.Command == "resume" && state != "paused" {
			return Goal{}, fault.Conflict
		}
		if progressCommand {
			if in.Command == "record_progress" && state != "active" {
				return Goal{}, fault.Conflict
			}
			if err = updateGoalProgress(ctx, tx, p.UserID, goal, in); err != nil {
				return Goal{}, err
			}
			if _, err = tx.Exec(ctx, `UPDATE goals SET version=version+1 WHERE user_id=$1 AND id=$2`, p.UserID, goal); err != nil {
				return Goal{}, err
			}
			// Progress edits only affect the current week or future observations. A prior week's review retains its authorization.
			if _, err = tx.Exec(ctx, `UPDATE goal_review_windows SET run_goal_version=$3 WHERE user_id=$1 AND goal_id=$2
			    AND state IN ('running','prepared') AND run_goal_version=$3-1`, p.UserID, goal, version+1); err != nil {
				return Goal{}, err
			}
		} else {
			// Future scheduled windows survive pause/resume. Cancellation revokes them all.
			if err = s.skipGoalWindows(ctx, tx, p.UserID, goal, in.Command); err != nil {
				return Goal{}, err
			}
			if _, err = tx.Exec(ctx, `UPDATE goals SET state=$3,version=version+1 WHERE user_id=$1 AND id=$2`, p.UserID, goal, next); err != nil {
				return Goal{}, err
			}
			if err = completeGoal(ctx, tx, p.UserID, goal); err != nil {
				return Goal{}, err
			}
		}
		if err = saveCommand(ctx, tx, p.UserID, scope, in.Key, in, Object{"goal_id": goal}); err != nil {
			return Goal{}, err
		}
		return s.readGoal(ctx, tx, p.UserID, goal)
	})
}
func completeGoal(ctx context.Context, tx pgx.Tx, owner, goal string) error {
	_, err := tx.Exec(ctx, `UPDATE goals SET state='completed',version=version+1 WHERE user_id=$1 AND id=$2 AND state IN ('active','paused') AND NOT EXISTS(SELECT 1 FROM goal_review_windows WHERE goal_id=$2 AND state IN ('scheduled','running','prepared'))`, owner, goal)
	return err
}
func (s *Service) skipGoalWindows(ctx context.Context, tx pgx.Tx, owner, goal, command string) error {
	rows, err := tx.Query(ctx, `SELECT week_no FROM goal_review_windows WHERE user_id=$1 AND goal_id=$2 AND (state IN ('running','prepared') OR state='scheduled' AND (due_at<=now() OR $3='cancel')) ORDER BY week_no FOR UPDATE`, owner, goal, command)
	if err != nil {
		return err
	}
	weeks, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return err
	}
	for _, week := range weeks {
		if err = s.closeGoalWindow(ctx, tx, owner, goal, week, "skipped", "authorization_changed"); err != nil {
			return err
		}
	}
	return nil
}

// Goal is the single writer for window terminal state and pending report cleanup.
func (s *Service) closeGoalWindow(ctx context.Context, tx pgx.Tx, owner, goal string, week int, state, reason string) error {
	var run *string
	err := tx.QueryRow(ctx, `UPDATE goal_review_windows SET state=$4,reason=$5,evidence_digest=NULL WHERE user_id=$1 AND goal_id=$2 AND week_no=$3 AND state IN ('scheduled','running','prepared') RETURNING run_id::text`, owner, goal, week, state, reason).Scan(&run)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if run != nil {
		for _, q := range []string{`UPDATE prepared_outputs SET state='suppressed',body=NULL WHERE user_id=$1 AND run_id=$2 AND state IN ('pending','failed')`, `UPDATE jobs SET state='canceled' WHERE user_id=$1 AND run_id=$2 AND state IN ('queued','leased')`, `UPDATE runs SET state='canceled',reason='goal_closed',version=version+1,lease_token=NULL WHERE user_id=$1 AND id=$2 AND state NOT IN ('failed','succeeded','canceled')`, `DELETE FROM run_slots WHERE user_id=$1 AND run_id=$2`} {
			if _, err = tx.Exec(ctx, q, owner, *run); err != nil {
				return err
			}
		}
	}
	return nil
}
