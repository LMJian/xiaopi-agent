package product

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/auth"
)

func (s *Service) StartMaintenance(ctx context.Context) func() {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			check, cancel := context.WithTimeout(ctx, 4*time.Second)
			err := s.maintain(check)
			cancel()
			if err != nil && ctx.Err() == nil {
				slog.Warn("product maintenance failed")
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { <-done }
}

// Keep retryable bodies until the original deadline. Use the same predicate
// when selecting accounts and when rechecking their outputs under the lock.
const outputNeedsCleanup = `(
    (p.state='failed' AND p.body IS NOT NULL AND p.deadline<=now())
    OR (p.state='pending' AND (p.deadline<=now() OR (
        EXISTS(SELECT 1 FROM jobs j WHERE j.user_id=p.user_id AND j.kind='publish' AND j.payload->>'run_id'=p.run_id::text AND j.state='failed')
        AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.user_id=p.user_id AND j.kind='publish' AND j.payload->>'run_id'=p.run_id::text AND j.state IN ('queued','leased'))
    )))
)`

func (s *Service) maintain(ctx context.Context) error {
	scheduleError := s.maintainSchedules(ctx)
	goalError := s.maintainGoals(ctx)
	rows, err := s.pool.Query(ctx, `SELECT t.user_id::text,t.id::text FROM topic_settings s JOIN tasks t ON t.id=s.task_id
   JOIN users u ON u.id=t.user_id WHERE u.active AND t.intent_state='active' AND t.active_run_id IS NULL AND s.next_due<=now()
   ORDER BY s.next_due LIMIT 12`)
	if err != nil {
		return err
	}
	type topicTarget struct{ owner, task string }
	topics, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (topicTarget, error) {
		var target topicTarget
		err := r.Scan(&target.owner, &target.task)
		return target, err
	})
	if err != nil {
		return err
	}
	failures := []error{scheduleError, goalError, s.maintainDispatches(ctx)}
	for _, t := range topics {
		failures = append(failures, s.scheduleTopic(ctx, t.owner, t.task))
	}
	rows, err = s.pool.Query(ctx, `SELECT DISTINCT active.user_id::text FROM (
   SELECT user_id FROM tasks WHERE lifecycle_state='open' AND expires_at<=now()
   UNION SELECT t.user_id FROM tasks t JOIN subscriptions s ON s.task_id=t.id WHERE t.lifecycle_state='expired' AND s.state<>'retired'
   UNION SELECT t.user_id FROM tasks t JOIN runs r ON r.id=t.active_run_id LEFT JOIN prepared_outputs p ON p.run_id=r.id
    WHERE r.state IN ('failed','canceled') OR (r.state='succeeded' AND p.state IN ('suppressed','failed')) OR t.expires_at<=now()
   UNION SELECT user_id FROM tool_operations WHERE expires_at<=now() AND state IN ('awaiting_approval','ready','executing')
   UNION SELECT p.user_id FROM prepared_outputs p WHERE `+outputNeedsCleanup+`
   UNION SELECT user_id FROM notifications WHERE state='pending' AND deadline<=now()
   UNION SELECT d.user_id FROM run_drafts d JOIN runs r ON r.id=d.run_id WHERE r.state IN ('failed','canceled')
   UNION SELECT d.user_id FROM run_drafts d JOIN prepared_outputs p ON p.run_id=d.run_id WHERE p.state IN ('committed','failed','suppressed')
 ) active JOIN users u ON u.id=active.user_id WHERE u.active LIMIT 20`)
	if err != nil {
		return err
	}
	owners, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, owner := range owners {
		_, e := withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
			if _, err := auth.Lock(ctx, tx, owner, true); err != nil {
				return false, err
			}
			if err := s.timelineMaintenance(ctx, tx, owner); err != nil {
				return false, err
			}
			if err := s.expireEventSubscriptions(ctx, tx, owner); err != nil {
				return false, err
			}
			for _, q := range []string{
				`UPDATE task_schedules q SET next_fire_at=NULL FROM tasks t WHERE t.id=q.task_id AND q.user_id=$1 AND q.next_fire_at IS NOT NULL AND t.expires_at<=now()`,
				`UPDATE notifications SET state='failed' WHERE user_id=$1 AND state='pending' AND deadline<=now()`,
				`DELETE FROM run_drafts d USING runs r LEFT JOIN prepared_outputs p ON p.run_id=r.id
                   WHERE d.user_id=$1 AND d.run_id=r.id AND (r.state IN ('failed','canceled') OR p.state IN ('committed','failed','suppressed'))`,
				`UPDATE prepared_outputs p SET state='failed',body=CASE WHEN p.deadline<=now() THEN NULL ELSE p.body END
        WHERE p.user_id=$1 AND ` + outputNeedsCleanup,
				`UPDATE candidates SET state='expired',proposal=NULL WHERE user_id=$1 AND state IN ('pending_review','reviewing','deferred') AND deadline<=now()`,
				`UPDATE approvals SET state='expired',version=version+1 WHERE user_id=$1 AND state='pending' AND expires_at<=now()`,
				`UPDATE tool_operations SET state=CASE WHEN state='executing' THEN 'unknown' ELSE 'canceled' END,version=version+1
      WHERE user_id=$1 AND state IN ('awaiting_approval','ready','executing') AND expires_at<=now()`,
				`UPDATE task_occurrences o SET state='failed' FROM runs r LEFT JOIN prepared_outputs p ON p.run_id=r.id
      WHERE o.user_id=$1 AND o.run_id=r.id AND o.state='running'
      AND (r.state IN ('failed','canceled') OR (r.state='succeeded' AND p.state IN ('suppressed','failed')))`,
				`UPDATE tasks t SET active_run_id=NULL FROM task_occurrences o
              JOIN runs r ON r.id=o.run_id LEFT JOIN prepared_outputs p ON p.run_id=r.id
              WHERE t.user_id=$1 AND t.id=o.task_id AND t.active_run_id=o.run_id AND (o.state='failed'
                OR (o.state='succeeded' AND t.goal_kind='action' AND t.lifecycle_state='completed'
                  AND (r.state IN ('failed','canceled') OR p.state IN ('failed','suppressed'))))`,
				`UPDATE tasks SET lifecycle_state='expired',version=version+1 WHERE user_id=$1 AND lifecycle_state='open' AND expires_at<=now()`,
			} {
				if _, err := tx.Exec(ctx, q, owner); err != nil {
					return false, err
				}
			}
			return true, nil
		})
		failures = append(failures, e)
	}
	if _, err = s.pool.Exec(ctx, `DELETE FROM calendar_drafts WHERE ctid IN (SELECT ctid FROM calendar_drafts WHERE expires_at<=now() ORDER BY expires_at LIMIT 100)`); err != nil {
		failures = append(failures, err)
	}
	if _, err = s.pool.Exec(ctx, `DELETE FROM message_receipts WHERE ctid IN (SELECT ctid FROM message_receipts WHERE recorded_at<now()-interval '90 days' LIMIT 200)`); err != nil {
		failures = append(failures, err)
	}
	if _, err = s.pool.Exec(ctx, `DELETE FROM proactive_evidence_publications WHERE ctid IN (SELECT ctid FROM proactive_evidence_publications WHERE expires_at<=now() ORDER BY expires_at LIMIT 100)`); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

func (s *Service) maintainDispatches(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `UPDATE event_dispatches SET state='skipped',updated_at=now() WHERE id IN (
	  SELECT d.id FROM event_dispatches d JOIN subscriptions sub ON sub.id=d.subscription_id
	  JOIN tasks t ON t.id=sub.task_id JOIN events e ON e.id=d.event_id AND e.device_id=d.device_id
	  WHERE d.state='pending' AND LEAST(t.expires_at,e.occurred_at+t.max_delay_ms*interval '1 millisecond')<=now()
	  ORDER BY d.created_at,d.id LIMIT $1 FOR UPDATE OF d SKIP LOCKED)`, dispatchBatchSize)
	if err != nil {
		return err
	}
	rows, err := s.pool.Query(ctx, `SELECT d.user_id::text,d.device_id::text,min(d.created_at)
	  FROM event_dispatches d JOIN subscriptions sub ON sub.id=d.subscription_id
	  JOIN tasks t ON t.id=sub.task_id JOIN users u ON u.id=d.user_id JOIN watches w ON w.id=sub.watch_id
	  JOIN events e ON e.id=d.event_id AND e.device_id=d.device_id
	  WHERE d.state='pending' AND sub.state='active' AND u.active AND t.intent_state='active'
	    AND t.lifecycle_state='open' AND (t.active_run_id IS NULL OR w.rule->'emit'->>'on_new_subscription'<>'future_only')
	    AND LEAST(t.expires_at,e.occurred_at+t.max_delay_ms*interval '1 millisecond')>now()
	    AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.user_id=d.user_id AND j.dedupe_key='dispatch:'||d.id::text)
	  GROUP BY d.user_id,d.device_id ORDER BY min(d.created_at),d.user_id,d.device_id LIMIT 12`)
	if err != nil {
		return err
	}
	type target struct{ owner, device string }
	targets, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (target, error) {
		var t target
		var oldest time.Time
		err := r.Scan(&t.owner, &t.device, &oldest)
		return t, err
	})
	if err != nil {
		return err
	}
	var failures []error
	for _, t := range targets {
		_, err := withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
			if _, err := auth.Lock(ctx, tx, t.owner, true); err != nil {
				return false, err
			}
			err := s.queueDispatches(ctx, tx, t.owner, t.device, dispatchBatchSize)
			return err == nil, err
		})
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

func (s *Service) expireEventSubscriptions(ctx context.Context, tx pgx.Tx, owner string) error {
	rows, err := tx.Query(ctx, `SELECT t.id::text,t.origin_device_id::text FROM tasks t JOIN subscriptions s ON s.task_id=t.id
   WHERE t.user_id=$1 AND t.lifecycle_state IN ('open','expired') AND t.expires_at<=now() AND s.state<>'retired'
   ORDER BY t.expires_at LIMIT 16`, owner)
	if err != nil {
		return err
	}
	type expired struct{ task, device string }
	tasks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (expired, error) {
		var item expired
		err := row.Scan(&item.task, &item.device)
		return item, err
	})
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if err = s.taskSubscription(ctx, tx, owner, task.task, task.device, "canceled"); err != nil {
			return err
		}
	}
	return nil
}
