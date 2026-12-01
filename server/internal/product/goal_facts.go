package product

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The same predicate gates first result stamping, computation and publication.
// It joins the operation bound to the actual occurrence.
const reviewFactJoins = ` JOIN messages m ON m.user_id=t.user_id AND m.conversation_id=t.conversation_id
 JOIN conversation_runs cr ON cr.run_id=m.source_run_id AND cr.user_id=t.user_id AND cr.conversation_id=t.conversation_id
 JOIN task_occurrences oc ON oc.id=cr.occurrence_id AND oc.user_id=t.user_id AND oc.task_id=t.id AND oc.run_id=m.source_run_id
 LEFT JOIN tool_operations op ON op.id=oc.operation_id AND op.user_id=t.user_id AND op.run_id=oc.run_id`
const reviewFactEligible = ` t.lifecycle_state='completed' AND m.role='assistant' AND m.body IS NOT NULL AND oc.state='succeeded' AND cr.task_continuation_mode IS DISTINCT FROM 'review' AND
 ((t.kind='one_off' AND t.goal_kind='action' AND op.action='calendar.create' AND op.state='succeeded' AND NOT op.disputed AND op.result_provenance IN ('provider_verified','user_confirmed')) OR (t.kind='event' AND t.goal_kind='notify'))`

func stampReviewFact(ctx context.Context, tx pgx.Tx, owner, message string) error {
	_, err := tx.Exec(ctx, `UPDATE tasks SET review_ready_at=now(),review_ready_message_id=$2 WHERE user_id=$1 AND review_ready_at IS NULL AND id IN (SELECT t.id FROM tasks t `+reviewFactJoins+` WHERE t.user_id=$1 AND m.id=$2 AND `+reviewFactEligible+`)`, owner, message)
	return err
}

type goalEvidence struct {
	Task             string    `json:"task_id"`
	TaskVersion      int64     `json:"task_version"`
	Ready            time.Time `json:"review_ready_at"`
	Message          string    `json:"message_id"`
	MessageVersion   int64     `json:"message_version"`
	Operation        *string   `json:"operation_id"`
	OperationVersion *int64    `json:"operation_version"`
	Kind             string    `json:"-"`
}

func selectGoalEvidence(ctx context.Context, tx pgx.Tx, owner string, start, end time.Time) ([]goalEvidence, error) {
	rows, err := tx.Query(ctx, `SELECT t.id::text,t.version,t.review_ready_at,m.id::text,m.version,CASE WHEN t.goal_kind='action' THEN op.id::text END,CASE WHEN t.goal_kind='action' THEN op.version END,t.kind FROM tasks t `+reviewFactJoins+` WHERE t.user_id=$1 AND m.id=t.review_ready_message_id AND t.review_ready_at>=$2 AND t.review_ready_at<$3 AND `+reviewFactEligible+` ORDER BY t.review_ready_at,t.id LIMIT 21`, owner, start, end)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (goalEvidence, error) {
		var e goalEvidence
		err := row.Scan(&e.Task, &e.TaskVersion, &e.Ready, &e.Message, &e.MessageVersion, &e.Operation, &e.OperationVersion, &e.Kind)
		return e, err
	})
}
func goalReport(week int, zone string, evidence []goalEvidence) string {
	var out strings.Builder
	fmt.Fprintf(&out, "第 %d 周回顾\n时区 %s\n", week, zone)
	if len(evidence) > 20 {
		out.WriteString("已确认完成超过20项，以下列出前20项。\n")
	} else {
		fmt.Fprintf(&out, "已确认完成 %d 项。\n", len(evidence))
	}
	location, _ := time.LoadLocation(zone)
	for i, e := range evidence {
		if i == 20 {
			break
		}
		kind := "条件提醒"
		if e.Kind == "one_off" {
			kind = "日历任务"
		}
		fmt.Fprintf(&out, "%d. %s · %s · 结果 %s\n", i+1, e.Ready.In(location).Format("2006-01-02 15:04"), kind, e.Message)
	}
	return out.String()
}
