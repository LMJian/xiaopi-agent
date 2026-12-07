package product

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"personal-agent/server/internal/fault"
)

func nextContinuation(t *testing.T, task Task, text string) PostMessage {
	t.Helper()
	if task.Detail == nil || task.Detail.Latest == nil {
		t.Fatal("task has no current attempt")
	}
	return PostMessage{ClientID: id(), Content: text, TargetTask: task.ID, Continuation: &TaskContinuation{Mode: "revise", Version: task.Version, Occurrence: task.Detail.Latest.ID, OperationVersion: task.Detail.Latest.OperationVersion}}
}

func TestNextTaskReviseClarifyCompleteAndReview(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, original, approval := acceptanceCalendar(t, ctx, s, user)
	page, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	tasks := page["items"].([]Task)
	if len(tasks) != 1 {
		t.Fatal("first pending approval did not create exactly one task")
	}
	task := tasks[0]
	expiry := task.ExpiresAt
	if task.Detail.Stage != "awaiting_approval" || !slices.Contains(task.Detail.Actions, "revise") {
		t.Fatal("pending calendar task lacks continuation actions")
	}
	var originalArgs CalendarArguments
	check(t, json.Unmarshal(approval.Arguments, &originalArgs))
	rename := nextContinuation(t, task, "TEST_CALENDAR 只改标题为“合成新标题”")
	revised, err := s.Post(ctx, user, conversation.ID, rename)
	check(t, err)
	again, err := s.Post(ctx, user, conversation.ID, rename)
	check(t, err)
	if revised != again {
		t.Fatal("message replay changed run identity")
	}
	rename.Content += "changed"
	_, err = s.Post(ctx, user, conversation.ID, rename)
	if !errors.Is(err, fault.Conflict) {
		t.Fatal("same key accepted different continuation input")
	}
	old, err := s.runtime.Get(ctx, user, original.RunID)
	check(t, err)
	if old.State != "canceled" {
		t.Fatal("revision retained old running attempt")
	}
	_, err = s.Decide(ctx, user, approval.ID, Decision{Version: approval.Version, Choice: "allow", Key: id()})
	if !errors.Is(err, fault.Conflict) {
		t.Fatal("old approval remained executable")
	}
	work(t, ctx, s, "agent-shared", s.Main)
	currentPage, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	current := currentPage["items"].([]Approval)[0]
	var args CalendarArguments
	check(t, json.Unmarshal(current.Arguments, &args))
	if args.Title != "合成新标题" || args.Start != originalArgs.Start || args.End != originalArgs.End {
		t.Fatal("title-only revision changed original absolute time")
	}
	_, err = s.Decide(ctx, user, current.ID, Decision{Version: current.Version, Choice: "deny", Key: id()})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	task, err = s.Task(ctx, user, task.ID)
	check(t, err)
	if task.ExpiresAt != expiry || !slices.Contains(task.Detail.Actions, "revise") {
		t.Fatal("rejection extended deadline or prevented an unexecuted retry")
	}
	ambiguous := nextContinuation(t, task, "TEST_CALENDAR 改到明晚")
	_, err = s.Post(ctx, user, conversation.ID, ambiguous)
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	task, err = s.Task(ctx, user, task.ID)
	check(t, err)
	if task.Detail.Stage != "needs_input" || task.Detail.Latest.OperationID != nil || task.Detail.ResultMessage != nil {
		t.Fatal("ambiguous revision created an operation or replaced the business result")
	}
	full := nextContinuation(t, task, "TEST_CALENDAR 2027-01-03 21:00–21:05 UTC")
	_, err = s.Post(ctx, user, conversation.ID, full)
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	currentPage, err = s.Approvals(ctx, user, "pending", "")
	check(t, err)
	current = currentPage["items"].([]Approval)[0]
	command := acceptanceCommand(t, ctx, s, user, device, current)
	permit, err := s.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
	check(t, err)
	if permit["granted"] != true {
		t.Fatal("new attempt did not grant one execution")
	}
	_, err = s.Result(ctx, device, command.ID, CommandResult{Operation: command.Operation, Digest: command.Digest, State: "succeeded", Result: Object{"verified": true}, Key: id()})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	task, err = s.Task(ctx, user, task.ID)
	check(t, err)
	if task.ExpiresAt != expiry || task.Detail.Stage != "completed" || task.Detail.ResultMessage == nil {
		t.Fatal("completion changed task identity/deadline or lost the result")
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM tasks`) != 1 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations WHERE state='succeeded'`) != 1 {
		t.Fatal("revision created another task or repeated external execution")
	}
	oldResult := *task.Detail.ResultMessage
	occurrences := acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences`)
	operations := acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations`)
	review := PostMessage{ClientID: id(), Content: "解释当前任务的结果", TargetTask: task.ID, Continuation: &TaskContinuation{Mode: "review", Version: task.Version}}
	// The model must receive no write or memory tool during a read-only review.
	s.model.http.Transport = responseFixture(func(r *http.Request) (*http.Response, error) {
		var request Object
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		if tools, exists := request["tools"]; exists && len(tools.([]any)) > 0 {
			t.Error("review exposed tools")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"任务结果已确认，可查看原始消息。"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":10}}`))}, nil
	})
	_, err = s.Post(ctx, user, conversation.ID, review)
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	after, err := s.Task(ctx, user, task.ID)
	check(t, err)
	if after.Version != task.Version || after.Detail.ResultMessage == nil || *after.Detail.ResultMessage != oldResult || acceptanceCount(t, ctx, s, `SELECT count(*) FROM task_occurrences`) != occurrences || acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations`) != operations {
		t.Fatal("read-only review mutated business attempts or replaced the result")
	}
	_, err = s.Task(ctx, Session{UserID: id()}, task.ID)
	if !errors.Is(err, fault.NotFound) {
		t.Fatal("foreign task detail was visible")
	}
}

func TestNextTaskRevisionRacesExecution(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, _, approval := acceptanceCalendar(t, ctx, s, user)
	command := acceptanceCommand(t, ctx, s, user, device, approval)
	page, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	task := page["items"].([]Task)[0]
	in := nextContinuation(t, task, "TEST_CALENDAR 2027-01-03 21:00–21:05 UTC")
	type outcome struct {
		granted bool
		err     error
	}
	started := make(chan outcome, 1)
	revised := make(chan error, 1)
	go func() {
		permit, err := s.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
		started <- outcome{permit["granted"] == true, err}
	}()
	go func() { _, err := s.Post(ctx, user, conversation.ID, in); revised <- err }()
	result, revisionErr := <-started, <-revised
	check(t, result.err)
	if result.granted {
		if !errors.Is(revisionErr, fault.Conflict) {
			t.Fatal("revision overtook a granted external operation")
		}
	} else {
		check(t, revisionErr)
	}
}

func TestNextTaskExistingReminderActionsAndExpiry(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	reminder := acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
	task, err := s.Task(ctx, user, reminder)
	check(t, err)
	if !slices.Contains(task.Detail.Actions, "edit_reminder") {
		t.Fatal("existing reminder edit disappeared")
	}
	_, err = s.TaskIntent(ctx, user, task.ID, UpdateTask{Version: task.Version, Command: "pause", Key: id()})
	check(t, err)
	task, err = s.Task(ctx, user, task.ID)
	check(t, err)
	if task.Detail.Stage != "paused" || !slices.Contains(task.Detail.Actions, "edit_reminder") {
		t.Fatal("paused reminder cannot be edited")
	}
	_, err = s.TaskIntent(ctx, user, task.ID, UpdateTask{Version: task.Version, Command: "update", Key: id(), Changes: json.RawMessage(`{"instruction":"合成修改后的提醒"}`)})
	check(t, err)
	task, err = s.Task(ctx, user, task.ID)
	check(t, err)
	if task.Intent != "paused" {
		t.Fatal("editing resumed a paused reminder")
	}
	// Expiry is a server fact and cannot be extended by a continuation.
	other, _, _ := acceptanceCalendar(t, ctx, s, user)
	page, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	for _, candidate := range page["items"].([]Task) {
		if candidate.Goal == "action" {
			task = candidate
		}
	}
	_, err = s.pool.Exec(ctx, `UPDATE tasks SET expires_at=now()-interval '1 second' WHERE id=$1`, task.ID)
	check(t, err)
	_, err = s.Post(ctx, user, other.ID, nextContinuation(t, task, "TEST_CALENDAR 2027-01-03 21:00–21:05 UTC"))
	if !errors.Is(err, fault.Conflict) {
		t.Fatal("expired task accepted a new write attempt")
	}
}
