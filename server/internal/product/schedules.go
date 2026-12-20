package product

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
)

const scheduleBatchSize = 32
const scheduleMaxDelay = int64(15 * time.Minute / time.Millisecond)

type ScheduleInput struct {
	Zone       string `json:"time_zone"`
	First      int64  `json:"first_fire_at_ms"`
	Recurrence string `json:"recurrence"`
	WeekDays   []int  `json:"week_days,omitempty"`
}

type Schedule struct {
	ScheduleInput
	Next *int64 `json:"next_fire_at_ms"`
}

func (in ScheduleInput) validate(now time.Time, expiresAt int64) error {
	zone, err := time.LoadLocation(in.Zone)
	if err != nil || in.Zone == "" || in.Zone == "Local" || len(in.Zone) > 128 {
		return fault.Invalid
	}
	first := time.UnixMilli(in.First)
	if !first.After(now) || in.First >= expiresAt {
		return fault.Invalid
	}
	if in.Recurrence == "weekly" {
		previous := 0
		for _, day := range in.WeekDays {
			if day <= previous || day > 7 {
				return fault.Invalid
			}
			previous = day
		}
	} else if in.WeekDays != nil {
		return fault.Invalid
	}
	if !in.includes(first.In(zone).Weekday()) {
		return fault.Invalid
	}
	return nil
}

func (in ScheduleInput) includes(weekday time.Weekday) bool {
	switch in.Recurrence {
	case "once", "daily":
		return true
	case "weekdays":
		return weekday >= time.Monday && weekday <= time.Friday
	case "weekly":
		return slices.Contains(in.WeekDays, (int(weekday)+6)%7+1)
	}
	return false
}

// nextScheduled returns the first eligible instant on or after the supplied bound.
func nextScheduled(in ScheduleInput, zone *time.Location, bound time.Time) time.Time {
	first := time.UnixMilli(in.First)
	if !first.Before(bound) {
		return first
	}
	if in.Recurrence == "once" {
		return time.Time{}
	}
	local := bound.In(zone)
	date := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	wall := first.In(zone)
	// A once-a-week reminder can skip its next selected day during a DST gap.
	for day := 0; day <= 14; day++ {
		if in.includes(date.Weekday()) {
			candidate := time.Date(date.Year(), date.Month(), date.Day(), wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), time.UTC)
			instant := firstWallInstant(candidate, zone)
			if !instant.IsZero() && !instant.Before(bound) {
				return instant
			}
		}
		date = date.AddDate(0, 0, 1)
	}
	return time.Time{}
}

// Resolve the civil timestamp against every offset near that date. During a clock
// overlap only its first occurrence is eligible. A clock gap has no candidate.
func firstWallInstant(wall time.Time, zone *time.Location) time.Time {
	var first time.Time
	end := wall.Add(36 * time.Hour)
	for cursor := wall.Add(-36 * time.Hour); cursor.Before(end); {
		local := cursor.In(zone)
		_, offset := local.Zone()
		since, until := local.ZoneBounds()
		instant := wall.Add(-time.Duration(offset) * time.Second)
		if (since.IsZero() || !instant.Before(since)) && (until.IsZero() || instant.Before(until)) &&
			(first.IsZero() || instant.Before(first)) {
			first = instant
		}
		if until.IsZero() || !until.After(cursor) {
			break
		}
		cursor = until
	}
	return first
}

func putSchedule(ctx context.Context, tx pgx.Tx, owner, task, intent string, in ScheduleInput, expiresAt int64) error {
	zone, err := time.LoadLocation(in.Zone)
	if err != nil {
		return err
	}
	var next *time.Time
	if intent == "active" {
		at := nextScheduled(in, zone, time.Now())
		if !at.IsZero() && at.UnixMilli() < expiresAt {
			next = &at
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO task_schedules(user_id,task_id,time_zone,first_fire_at,next_fire_at,recurrence,week_days)
	    VALUES($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(task_id) DO UPDATE SET time_zone=EXCLUDED.time_zone,
	    first_fire_at=EXCLUDED.first_fire_at,next_fire_at=EXCLUDED.next_fire_at,recurrence=EXCLUDED.recurrence,week_days=EXCLUDED.week_days`,
		owner, task, in.Zone, time.UnixMilli(in.First), next, in.Recurrence, in.WeekDays)
	return err
}

func readSchedule(ctx context.Context, tx pgx.Tx, owner, task string) (ScheduleInput, error) {
	var in ScheduleInput
	err := tx.QueryRow(ctx, `SELECT time_zone,(extract(epoch FROM first_fire_at)*1000)::bigint,recurrence,week_days
	    FROM task_schedules WHERE user_id=$1 AND task_id=$2`, owner, task).Scan(&in.Zone, &in.First, &in.Recurrence, &in.WeekDays)
	return in, err
}

func (s *Service) maintainSchedules(ctx context.Context) error {
	type target struct{ owner, task string }
	rows, err := s.pool.Query(ctx, `SELECT q.user_id::text,q.task_id::text FROM task_schedules q
	    JOIN tasks t ON t.user_id=q.user_id AND t.id=q.task_id JOIN users u ON u.id=q.user_id
	    WHERE q.next_fire_at<=now() AND t.intent_state='active' AND t.lifecycle_state='open' AND t.expires_at>now()
	      AND t.active_run_id IS NULL AND u.active
	    ORDER BY q.next_fire_at,q.task_id LIMIT $1`, scheduleBatchSize)
	if err != nil {
		return err
	}
	targets, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (target, error) {
		var t target
		err := row.Scan(&t.owner, &t.task)
		return t, err
	})
	if err != nil {
		return err
	}
	var failure error
	for _, t := range targets {
		if ctx.Err() != nil {
			return errors.Join(failure, ctx.Err())
		}
		failure = errors.Join(failure, s.claimSchedule(ctx, t.owner, t.task))
	}
	return failure
}

func (s *Service) claimSchedule(ctx context.Context, owner, task string) error {
	_, err := withTx(ctx, s.pool, func(tx pgx.Tx) (struct{}, error) {
		empty := struct{}{}
		epoch, err := auth.Lock(ctx, tx, owner, true)
		if err != nil {
			return empty, err
		}
		var in ScheduleInput
		var due, expires, now time.Time
		var conversation string
		var delay, version int64
		err = tx.QueryRow(ctx, `SELECT q.time_zone,(extract(epoch FROM q.first_fire_at)*1000)::bigint,q.recurrence,q.week_days,
		    q.next_fire_at,t.expires_at,now(),t.conversation_id::text,t.version,t.max_delay_ms
		    FROM tasks t JOIN task_schedules q ON q.task_id=t.id AND q.user_id=t.user_id
		    WHERE t.id=$1 AND t.user_id=$2 AND t.intent_state='active' AND t.lifecycle_state='open'
		      AND t.expires_at>now() AND t.active_run_id IS NULL AND q.next_fire_at<=now() FOR UPDATE OF t,q`,
			task, owner).Scan(&in.Zone, &in.First, &in.Recurrence, &in.WeekDays, &due, &expires, &now, &conversation, &version, &delay)
		if errors.Is(err, pgx.ErrNoRows) {
			return empty, nil
		}
		if err != nil {
			return empty, err
		}
		zone, err := time.LoadLocation(in.Zone)
		if err != nil {
			return empty, err
		}
		grace := time.Duration(delay) * time.Millisecond
		if !due.Add(grace).After(now) {
			due = nextScheduled(in, zone, now.Add(-grace).Add(time.Nanosecond))
		}
		var next *time.Time
		if at := nextScheduled(in, zone, now.Add(time.Nanosecond)); !at.IsZero() && at.Before(expires) {
			next = &at
		}
		if _, err = tx.Exec(ctx, `UPDATE task_schedules SET next_fire_at=$3 WHERE user_id=$1 AND task_id=$2`, owner, task, next); err != nil {
			return empty, err
		}
		if due.IsZero() || due.After(now) {
			return empty, nil
		}
		deadline := due.Add(grace)
		if expires.Before(deadline) {
			deadline = expires
		}
		if !deadline.After(now) {
			return empty, nil
		}
		occurrence, err := createReminderOccurrence(ctx, tx, owner, task, "schedule", strconv.FormatInt(due.UnixMilli(), 10), deadline)
		if err != nil || occurrence == "" {
			return empty, err
		}
		run, err := s.startReminderRun(ctx, tx, owner, epoch, task, conversation, "", occurrence, version, deadline)
		if err != nil {
			return empty, err
		}
		return empty, appendRunTaskEvent(ctx, tx, owner, run, taskEvent{Key: "attempt-started:" + run, Kind: "attempt_started"})
	})
	return err
}
