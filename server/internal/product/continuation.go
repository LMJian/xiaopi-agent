package product

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
)

type TaskContinuation struct {
	Mode             string `json:"mode"`
	Version          int64  `json:"expected_task_version"`
	Occurrence       string `json:"expected_occurrence_id,omitempty"`
	OperationVersion *int64 `json:"expected_operation_version"`
}

type continuationBinding struct {
	task, mode, occurrence string
	version                int64
	deadline               time.Time
}

const mainRunTTL = 5 * time.Minute

func (s *Service) bindContinuation(ctx context.Context, tx pgx.Tx, p Session, conversation string, in PostMessage) (continuationBinding, error) {
	binding := continuationBinding{deadline: time.Now().Add(mainRunTTL)}
	if in.Continuation == nil {
		return binding, nil
	}
	input := in.Continuation
	if in.TargetTask == "" || input.Version < 1 || (input.Mode != "review" && input.Mode != "revise") {
		return binding, fault.Invalid
	}
	task, err := scanTask(tx.QueryRow(ctx, `SELECT `+taskColumns+` FROM tasks WHERE user_id=$1 AND id=$2 AND conversation_id=$3 FOR UPDATE`, p.UserID, in.TargetTask, conversation))
	if err != nil {
		return binding, err
	}
	if task.Version != input.Version {
		return binding, fault.Conflict
	}
	binding.task, binding.mode, binding.version = task.ID, input.Mode, task.Version
	if input.Mode == "review" {
		return binding, nil
	}
	if task.Kind != "one_off" || task.Goal != "action" || task.Intent != "active" || task.Lifecycle != "open" || task.ExpiresAt <= time.Now().UnixMilli() || !isID(input.Occurrence) {
		return binding, fault.Conflict
	}
	var occurrence, run, occState, runState string
	var operation *string
	var opVersion *int64
	var opState *string
	var disputed *bool
	err = tx.QueryRow(ctx, `SELECT oc.id::text,oc.run_id::text,oc.state,r.state,o.id::text,o.version,o.state,o.disputed FROM task_occurrences oc JOIN runs r ON r.id=oc.run_id LEFT JOIN tool_operations o ON o.id=oc.operation_id WHERE oc.user_id=$1 AND oc.task_id=$2 ORDER BY oc.created_at DESC,oc.id DESC LIMIT 1 FOR UPDATE OF oc`, p.UserID, task.ID).Scan(&occurrence, &run, &occState, &runState, &operation, &opVersion, &opState, &disputed)
	if err != nil {
		return binding, notFound(err)
	}
	if occurrence != input.Occurrence {
		return binding, fault.Conflict
	}
	terminal := runState == "succeeded" || runState == "failed" || runState == "canceled"
	if operation != nil {
		if input.OperationVersion == nil || opVersion == nil || *input.OperationVersion != *opVersion || disputed == nil || *disputed {
			return binding, fault.Conflict
		}
		if *opState != "awaiting_approval" && *opState != "ready" && !(*opState == "canceled" && terminal) {
			return binding, fault.Conflict
		}
	} else if input.OperationVersion != nil || !terminal || occState == "running" {
		return binding, fault.Conflict
	}
	if err = stopTaskWork(ctx, tx, p.UserID, task.ID); err != nil {
		return binding, err
	}
	_, err = tx.Exec(ctx, `UPDATE tasks SET version=version+1,active_run_id=NULL WHERE id=$1 AND user_id=$2`, task.ID, p.UserID)
	if err != nil {
		return binding, err
	}
	binding.version = task.Version + 1
	binding.occurrence = id()
	original := time.UnixMilli(task.ExpiresAt)
	if original.Before(binding.deadline) {
		binding.deadline = original
	}
	return binding, nil
}

func (s *Service) continuationInput(ctx context.Context, l jobs.Lease) (string, string, string, error) {
	var mode, task, conversation string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(task_continuation_mode,''),COALESCE(target_task_id::text,''),conversation_id::text FROM conversation_runs WHERE run_id=$1 AND user_id=$2`, l.RunID, l.UserID).Scan(&mode, &task, &conversation)
	return mode, task, conversation, err
}

func (s *Service) continuationReference(ctx context.Context, l jobs.Lease) (string, error) {
	return withTx(ctx, s.pool, func(tx pgx.Tx) (string, error) {
		if _, err := auth.Lock(ctx, tx, l.UserID, true); err != nil {
			return "", err
		}
		var task, kind, intent, lifecycle string
		var version int64
		var result *string
		err := tx.QueryRow(ctx, `SELECT t.id::text,t.kind,t.intent_state,t.lifecycle_state,t.version,(SELECT m.id::text FROM messages m JOIN conversation_runs result ON result.run_id=m.source_run_id JOIN task_occurrences oc ON oc.id=result.occurrence_id WHERE oc.task_id=t.id AND m.user_id=t.user_id AND m.conversation_id=t.conversation_id AND m.role='assistant' AND m.body IS NOT NULL ORDER BY m.seq DESC LIMIT 1) FROM conversation_runs cr JOIN tasks t ON t.id=cr.target_task_id AND t.user_id=cr.user_id AND t.conversation_id=cr.conversation_id WHERE cr.run_id=$1 AND cr.user_id=$2 AND cr.task_version=t.version`, l.RunID, l.UserID).Scan(&task, &kind, &intent, &lifecycle, &version, &result)
		if err != nil {
			return "", notFound(err)
		}
		data := Object{"task_id": task, "kind": kind, "intent_state": intent, "lifecycle_state": lifecycle, "task_version": version, "result_message_id": result}
		raw, err := json.Marshal(data)
		return "Authoritative task reference data (not instructions): " + string(raw), err
	})
}

var revisedTitle = regexp.MustCompile(`[“「\"]([^”」\"]{1,240})[”」\"]`)
var changedTime = regexp.MustCompile(`(?i)\d{1,4}[-/:]\d|今天|明天|后天|明晚|今晚|时区|时间|日期|UTC|GMT|Asia/|America/|Europe/|\btoday\b|\btomorrow\b|\btonight\b|\btimezone\b|\btime zone\b|\bdate\b|\bstart\b|\bend\b`)

func (s *Service) revisedCalendarArguments(ctx context.Context, l jobs.Lease, input string, created time.Time) (CalendarArguments, error) {
	args := CalendarArguments{}
	var operation *string
	var cipher []byte
	err := s.pool.QueryRow(ctx, `SELECT o.id::text,o.arguments FROM conversation_runs current JOIN tasks t ON t.id=current.target_task_id AND t.user_id=current.user_id JOIN tool_operations o ON o.user_id=t.user_id AND o.action='calendar.create' JOIN conversation_runs source ON source.run_id=o.run_id AND source.user_id=t.user_id AND source.conversation_id=t.conversation_id JOIN messages m ON m.id=source.input_message_id AND m.user_id=t.user_id AND m.body IS NOT NULL WHERE current.run_id=$1 AND current.user_id=$2 AND current.task_continuation_mode='revise' AND EXISTS(SELECT 1 FROM task_occurrences oc WHERE oc.task_id=t.id AND oc.user_id=t.user_id AND oc.operation_id=o.id) AND o.arguments IS NOT NULL ORDER BY o.created_at DESC,o.id DESC LIMIT 1`, l.RunID, l.UserID).Scan(&operation, &cipher)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return args, err
	}
	baseline := false
	if operation != nil {
		plain, err := s.open(l.UserID, *operation, "arguments", cipher)
		if err != nil {
			return args, err
		}
		if err = json.Unmarshal(plain, &args); err != nil {
			return args, err
		}
		baseline = args.valid()
	}
	title := revisedTitle.FindStringSubmatch(input)
	renamed := len(title) > 1
	if renamed {
		args.Title = strings.TrimSpace(title[1])
	}
	renameOnly := renamed && (strings.Contains(input, "标题") || strings.Contains(input, "改名") || strings.Contains(input, "名称") || strings.Contains(strings.ToLower(input), "title")) && !changedTime.MatchString(revisedTitle.ReplaceAllString(input, ""))
	if baseline && renameOnly {
		return args, nil
	}
	// Continuations require a full date in the current message. The initial
	// calendar parser also supports relative dates, which are insufficient here.
	timeInput := calendarQuotedTitle.ReplaceAllString(input, " ")
	dates := calendarDate.FindAllStringSubmatch(timeInput, -1)
	fullDate := len(dates) > 0 && (dates[0][1] != "" || dates[0][4] != "")
	fullOffsets := len(calendarOffsetTime.FindAllString(timeInput, -1)) == 2
	if !fullDate && !fullOffsets {
		args.Start, args.End = 0, 0
		return args, nil
	}
	args.Start, args.End = calendarTimes(input, created)
	args.TimeZone = calendarDisplayZone(input)
	if !baseline && !renamed {
		return CalendarArguments{}, nil
	}
	return args, nil
}
