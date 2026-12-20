package product

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/fault"
)

const goalTaskLimit = 8
const goalProgressLimit = 30

type GoalProgressInput struct {
	Title        string `json:"title"`
	WeeklyTarget int    `json:"weekly_target"`
}

type GoalProgress struct {
	GoalProgressInput
	LinkedTasks []string `json:"linked_task_ids"`
}

type GoalProgressEntry struct {
	ID             string  `json:"entry_id"`
	Source         string  `json:"source"`
	At             int64   `json:"occurred_at_ms"`
	Task           *string `json:"task_id,omitempty"`
	TaskResultKind string  `json:"task_result_kind,omitempty"`
}

func (s *Service) addGoalProgress(ctx context.Context, tx pgx.Tx, owner, goal string, in GoalProgressInput) error {
	title := strings.TrimSpace(in.Title)
	if n := utf8.RuneCountInString(title); n < 1 || n > 120 || in.WeeklyTarget < 1 || in.WeeklyTarget > goalProgressLimit {
		return fault.Invalid
	}
	body, err := s.seal(owner, goal, "goal-title", []byte(title))
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO goal_progress_config(user_id,goal_id,title,weekly_target) VALUES($1,$2,$3,$4)`,
		owner, goal, body, in.WeeklyTarget)
	return err
}

func (s *Service) readGoalProgress(ctx context.Context, db goalReader, owner string, out *Goal) error {
	progress := GoalProgress{LinkedTasks: []string{}}
	var body []byte
	err := db.QueryRow(ctx, `SELECT c.title,c.weekly_target,ARRAY(SELECT l.task_id::text FROM goal_progress_tasks l
	    WHERE l.user_id=c.user_id AND l.goal_id=c.goal_id ORDER BY l.task_id)
	    FROM goal_progress_config c WHERE c.user_id=$1 AND c.goal_id=$2`, owner, out.ID).
		Scan(&body, &progress.WeeklyTarget, &progress.LinkedTasks)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	title, err := s.open(owner, out.ID, "goal-title", body)
	if err != nil {
		return err
	}
	progress.Title = string(title)
	out.Progress = &progress
	rows, err := db.Query(ctx, `SELECT e.week_no,e.id::text,e.source,(extract(epoch FROM e.occurred_at)*1000)::bigint,e.task_id::text,
	    CASE t.goal_kind WHEN 'notify' THEN 'reminder_published' WHEN 'action' THEN 'calendar_succeeded' ELSE '' END
	    FROM goal_progress_entries e LEFT JOIN tasks t ON t.user_id=e.user_id AND t.id=e.task_id
	    WHERE e.user_id=$1 AND e.goal_id=$2 ORDER BY e.week_no,e.occurred_at,e.id`, owner, out.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	byWeek := make(map[int][]GoalProgressEntry, len(out.Windows))
	for rows.Next() {
		var week int
		var entry GoalProgressEntry
		if err = rows.Scan(&week, &entry.ID, &entry.Source, &entry.At, &entry.Task, &entry.TaskResultKind); err != nil {
			return err
		}
		byWeek[week] = append(byWeek[week], entry)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for i := range out.Windows {
		window := &out.Windows[i]
		entries := byWeek[window.Week]
		if entries == nil {
			entries = []GoalProgressEntry{}
		}
		count := len(entries)
		window.ProgressCount, window.ProgressEntries = &count, &entries
	}
	return nil
}

func updateGoalProgress(ctx context.Context, tx pgx.Tx, owner, goal string, in UpdateGoal) error {
	var configured bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM goal_progress_config WHERE user_id=$1 AND goal_id=$2)`,
		owner, goal).Scan(&configured); err != nil {
		return err
	}
	if !configured {
		return fault.Conflict
	}
	if in.Command == "set_checkpoint" {
		tag, err := tx.Exec(ctx, `UPDATE goal_review_windows SET checkpoint_target=$4
		    WHERE user_id=$1 AND goal_id=$2 AND week_no=$3 AND state='scheduled' AND ends_at>clock_timestamp()`,
			owner, goal, *in.WeekNo, *in.CheckpointTarget)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fault.Conflict
		}
		return nil
	}
	if in.Command == "set_tasks" {
		ids := *in.TaskIDs
		if ids == nil || len(ids) > goalTaskLimit {
			return fault.Invalid
		}
		seen := map[string]bool{}
		for _, task := range ids {
			if !isID(task) || seen[strings.ToLower(task)] {
				return fault.Invalid
			}
			seen[strings.ToLower(task)] = true
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM tasks WHERE user_id=$1 AND id=ANY($2::uuid[]) AND goal_kind IN ('action','notify')`,
			owner, ids).Scan(&count); err != nil {
			return err
		}
		if count != len(ids) {
			return fault.NotFound
		}
		if _, err := tx.Exec(ctx, `DELETE FROM goal_progress_tasks WHERE user_id=$1 AND goal_id=$2 AND NOT (task_id=ANY($3::uuid[]))`, owner, goal, ids); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO goal_progress_tasks(user_id,goal_id,task_id)
		    SELECT $1,$2,task_id FROM unnest($3::uuid[]) task_id ON CONFLICT(goal_id,task_id) DO NOTHING`, owner, goal, ids)
		return err
	}
	return recordManualProgress(ctx, tx, owner, goal, *in.OccurredAt)
}

func recordManualProgress(ctx context.Context, tx pgx.Tx, owner, goal string, occurredAt int64) error {
	at := time.UnixMilli(occurredAt)
	var week int
	err := tx.QueryRow(ctx, `SELECT week_no FROM goal_review_windows WHERE user_id=$1 AND goal_id=$2 AND starts_at<=now() AND now()<ends_at
	    AND starts_at<=$3 AND $3<ends_at AND $3<=now() AND state='scheduled'`, owner, goal, at).Scan(&week)
	if errors.Is(err, pgx.ErrNoRows) {
		return fault.Conflict
	}
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO goal_progress_entries(id,user_id,goal_id,week_no,source,occurred_at)
	    SELECT $1,$2,$3,$4,'manual',$5 WHERE (SELECT count(*) FROM goal_progress_entries
	    WHERE goal_id=$3 AND week_no=$4 AND source='manual')<$6`, id(), owner, goal, week, at, goalProgressLimit)
	if err == nil && tag.RowsAffected() != 1 {
		return fault.Limited
	}
	return err
}

// Called under the user lock in the same transaction as a verified write or committed reminder.
func stampTaskProgress(ctx context.Context, tx pgx.Tx, owner, operation, run string) error {
	_, err := tx.Exec(ctx, `INSERT INTO goal_progress_entries(id,user_id,goal_id,week_no,source,occurred_at,task_id,occurrence_id)
	    SELECT gen_random_uuid(),o.user_id,l.goal_id,w.week_no,'task',now(),o.task_id,o.id
	    FROM task_occurrences o JOIN tasks t ON t.user_id=o.user_id AND t.id=o.task_id
	    JOIN goal_progress_tasks l ON l.user_id=o.user_id AND l.task_id=o.task_id
	    JOIN goals g ON g.user_id=o.user_id AND g.id=l.goal_id AND g.state='active'
	    JOIN goal_review_windows w ON w.goal_id=l.goal_id AND w.user_id=o.user_id
	    WHERE o.user_id=$1 AND o.state='succeeded' AND w.state='scheduled'
	      AND l.linked_at<=now() AND w.starts_at<=now() AND now()<w.ends_at
	      AND ((t.goal_kind='notify' AND o.run_id=NULLIF($3,'')::uuid) OR
	        (t.goal_kind='action' AND o.operation_id=NULLIF($2,'')::uuid AND EXISTS(
	          SELECT 1 FROM tool_operations op WHERE op.id=o.operation_id AND op.user_id=o.user_id
	          AND op.state='succeeded' AND NOT op.disputed AND op.result_provenance IN ('provider_verified','user_confirmed'))))
	      AND (SELECT count(*) FROM goal_progress_entries p
	           WHERE p.goal_id=w.goal_id AND p.week_no=w.week_no AND p.source='task')<$4
	    ON CONFLICT(goal_id,occurrence_id) DO NOTHING`, owner, operation, run, goalProgressLimit)
	return err
}

func goalProgressRecap(ctx context.Context, tx pgx.Tx, owner, goal string, week int) (string, error) {
	var target, count, manual int
	var checkpoint *int
	err := tx.QueryRow(ctx, `SELECT c.weekly_target,w.checkpoint_target,count(e.id),count(e.id) FILTER (WHERE e.source='manual')
	    FROM goal_progress_config c JOIN goal_review_windows w USING (user_id,goal_id)
	    LEFT JOIN goal_progress_entries e ON e.user_id=w.user_id AND e.goal_id=w.goal_id AND e.week_no=w.week_no
	    WHERE c.user_id=$1 AND c.goal_id=$2 AND w.week_no=$3 GROUP BY c.weekly_target,w.checkpoint_target`,
		owner, goal, week).Scan(&target, &checkpoint, &count, &manual)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	// The original aggregate is part of the evidence digest for pending reviews.
	if checkpoint == nil {
		return fmt.Sprintf("本周目标进展 %d / %d", count, target), nil
	}
	return fmt.Sprintf("本周共 %d 条进展，检查点按手动记录计算，已记 %d / %d 次。", count, manual, *checkpoint), nil
}
