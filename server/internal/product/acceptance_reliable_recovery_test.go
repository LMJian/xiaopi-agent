package product

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAcceptanceCalendarKeepsPartialInputAndFreezesEditedApproval(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)

	_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(),
		Content: "TEST_CALENDAR 「synthetic appointment」 2027-01-02 23:00–24:00"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	first, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	if len(first["items"].([]Approval)) != 0 {
		t.Fatal("a proposal without a time zone was sent for approval")
	}
	snapshot, err := s.Snapshot(ctx, user, conversation.ID, "", "")
	check(t, err)
	draft, ok := snapshot["calendar_draft"].(Object)
	if !ok || draft["fields"].(Object)["start_local"] != "23:00" || draft["fields"].(Object)["end_local"] != "24:00" {
		t.Fatalf("snapshot did not retain the known overnight fields: %#v", draft)
	}
	if fields := draft["missing_fields"].([]string); len(fields) != 1 || fields[0] != "time_zone" {
		t.Fatalf("snapshot changed the missing fields: %v", fields)
	}
	_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "TEST_CALENDAR_CONTINUE 北京时间"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	pending, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	approvals := pending["items"].([]Approval)
	if len(approvals) != 1 {
		t.Fatalf("wanted one completed proposal, got %d", len(approvals))
	}
	var args CalendarArguments
	check(t, json.Unmarshal(approvals[0].Arguments, &args))
	start := time.Date(2027, 1, 2, 15, 0, 0, 0, time.UTC).UnixMilli()
	end := time.Date(2027, 1, 2, 16, 0, 0, 0, time.UTC).UnixMilli()
	if args.Start != start || args.End != end || args.TimeZone != "Asia/Shanghai" {
		t.Fatalf("partial input lost its date, time, or time zone: %#v", args)
	}
	args.End += int64((15 * time.Minute) / time.Millisecond)
	decision := Decision{Version: approvals[0].Version, Choice: "allow", Key: id(), CalendarArguments: &args}
	_, err = s.Decide(ctx, user, approvals[0].ID, decision)
	check(t, err)
	_, err = s.Decide(ctx, user, approvals[0].ID, decision)
	check(t, err)
	inbox, err := s.Commands(ctx, device)
	check(t, err)
	commands := inbox["items"].([]Command)
	if len(commands) != 1 || commands[0].Operation != approvals[0].Operation || commands[0].Digest == approvals[0].Digest {
		t.Fatalf("edited approval did not freeze exactly one original operation")
	}
	frozen := commands[0].Arguments
	if frozen != args {
		t.Fatalf("device received %#v, want %#v", frozen, args)
	}
	snapshot, err = s.Snapshot(ctx, user, conversation.ID, "", "")
	check(t, err)
	if _, exists := snapshot["calendar_draft"]; exists {
		t.Fatal("completed proposal is still visible as a draft")
	}
	actionWire, ok := snapshot["runs"].([]Object)[0]["action"].(json.RawMessage)
	if !ok {
		t.Fatal("the originating run did not project an action")
	}
	var action struct {
		Approval  Approval
		Operation Operation
	}
	check(t, json.Unmarshal(actionWire, &action))
	if action.Approval.ID != approvals[0].ID || action.Operation.ID != commands[0].Operation || action.Operation.State != "ready" {
		t.Fatalf("snapshot did not follow the original approved action: %#v", action)
	}
	var drafts int
	check(t, s.pool.QueryRow(ctx, "SELECT count(*) FROM calendar_drafts WHERE conversation_id=$1", conversation.ID).Scan(&drafts))
	if drafts != 0 {
		t.Fatal("completed proposal left a live draft")
	}
}

func TestAcceptanceReminderEditsAreAppliedOnceToTheOriginalTask(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "TEST_REMINDER"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	page, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	approvals := page["items"].([]Approval)
	if len(approvals) != 1 {
		t.Fatalf("got %d approvals, want one", len(approvals))
	}
	original := approvals[0]
	var spec CreateTask
	check(t, json.Unmarshal(original.Arguments, &spec))
	spec.Rule.Conditions[0].Value++
	decision := Decision{Version: original.Version, Choice: "allow", Key: id(), ReminderArguments: &ReminderApprovalArguments{
		Instruction: "用户确认后的提醒", Expires: spec.Expires, Rule: spec.Rule,
	}}
	invalid := decision
	invalid.Choice = "deny"
	if _, err := s.Decide(ctx, user, original.ID, invalid); err == nil {
		t.Fatal("a deny accepted edited reminder parameters")
	}
	_, err = s.Decide(ctx, user, original.ID, decision)
	check(t, err)
	_, err = s.Decide(ctx, user, original.ID, decision)
	check(t, err)
	list, err := s.Tasks(ctx, user, "", "active")
	check(t, err)
	tasks := list["items"].([]Task)
	if len(tasks) != 1 || tasks[0].Instruction != decision.ReminderArguments.Instruction || tasks[0].Conversation != conversation.ID ||
		tasks[0].Device == nil || *tasks[0].Device != device.DeviceID || tasks[0].Rule.Conditions[0].Value != spec.Rule.Conditions[0].Value {
		t.Fatalf("approval failed to apply the edit once to the original conversation and device: %#v", tasks)
	}
}

func TestAcceptanceReplyRetryRetainsOriginalMessageAndResult(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	received, err := s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "合成恢复请求"})
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil {
		t.Fatal("expected the original run")
	}
	check(t, s.runtime.Finish(ctx, *lease, nil, errors.New("synthetic upstream interruption")))
	newRun, err := s.RetryReply(ctx, user, conversation.ID, received.RunID)
	check(t, err)
	repeat, err := s.RetryReply(ctx, user, conversation.ID, received.RunID)
	check(t, err)
	if newRun.RunID == received.RunID || repeat != newRun {
		t.Fatal("repeated retry did not identify the same new run")
	}
	work(t, ctx, s, "agent-shared", s.Main)
	_, err = s.pool.Exec(ctx, "UPDATE prepared_outputs SET state='failed' WHERE run_id=$1", newRun.RunID)
	check(t, err)
	_, err = s.pool.Exec(ctx, "UPDATE jobs SET state='failed' WHERE user_id=$1 AND dedupe_key=$2", user.UserID, "publish:"+newRun.RunID)
	check(t, err)
	publication, err := s.RetryReply(ctx, user, conversation.ID, strings.ToUpper(newRun.RunID))
	check(t, err)
	if publication != newRun {
		t.Fatal("publication retry created a different run")
	}
	work(t, ctx, s, "control", s.Publish)
	snapshot, err := s.Snapshot(ctx, user, conversation.ID, "", "")
	check(t, err)
	messages := snapshot["messages"].([]Message)
	if len(messages) != 2 || messages[0].ID != received.UserMessageID || messages[1].ReplyTo == nil || *messages[1].ReplyTo != messages[0].ID {
		t.Fatalf("reply did not belong to the original user message: %#v", messages)
	}
}
