package product

import (
	"bytes"
	"errors"
	"testing"

	"personal-agent/server/internal/fault"
)

func TestNextIntegratedContinuationTimelineSourcesGoalExportAndErase(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, _, _ := acceptanceCalendar(t, ctx, s, user)
	page, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	task := page["items"].([]Task)[0]
	_, err = s.Post(ctx, user, conversation.ID, nextContinuation(t, task, "TEST_CALENDAR 只改标题为“完整链路合成任务”"))
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	approvals, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	current := approvals["items"].([]Approval)
	if len(current) != 1 {
		t.Fatal("continuation retained obsolete approval")
	}
	updated, err := s.Task(ctx, user, task.ID)
	check(t, err)
	if updated.Instruction != "完整链路合成任务" || updated.Detail.Stage != "awaiting_approval" {
		t.Fatalf("the original task did not reflect its latest proposed date and approval: %#v", updated)
	}
	command := acceptanceCommand(t, ctx, s, user, device, current[0])
	permit, err := s.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
	check(t, err)
	if permit["granted"] != true {
		t.Fatal("first external write not granted")
	}
	_, err = s.Result(ctx, device, command.ID, CommandResult{Operation: command.Operation, Digest: command.Digest, State: "succeeded", Result: Object{"verified": true}, Key: id()})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	timeline, err := s.TaskTimeline(ctx, user, task.ID, "", "50")
	check(t, err)
	counts := map[string]int{}
	successfulResults := 0
	for _, item := range timeline["items"].([]TimelineItem) {
		counts[item.Kind]++
		if item.Kind == "operation_result" && item.Operation != nil && *item.Operation == command.Operation && item.Reason == "succeeded" {
			successfulResults++
		}
	}
	if counts["continuation_accepted"] != 1 || successfulResults != 1 || counts["message_committed"] != 1 {
		t.Fatalf("complete Task journey facts %v", counts)
	}
	memory, _, _ := nextConfirmedMemory(t, s, user, "Synthetic integrated confirmed preference")
	sources, err := s.MemorySources(ctx, user, memory.ID)
	check(t, err)
	if sources["items"].([]Object)[0]["availability"] != "available" {
		t.Fatal("confirmed source unavailable")
	}
	_, err = s.pool.Exec(ctx, `UPDATE tasks SET review_ready_at=now()-interval '2 days' WHERE id=$1`, task.ID)
	check(t, err)
	goal := nextDueGoal(t, s, user)
	models := acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps`)
	check(t, s.maintainGoals(ctx))
	work(t, ctx, s, "agent-shared", s.GoalReview)
	work(t, ctx, s, "control", s.Publish)
	goal, err = s.Goal(ctx, user, goal.ID)
	check(t, err)
	if goal.Reported != 1 || goal.Windows[0].Message == nil {
		t.Fatal("no weekly report for verified continued task")
	}
	_, err = s.Message(ctx, user, goal.Conversation, *goal.Windows[0].Message)
	check(t, err)
	exported, err := s.ExportMemories(ctx, user, ExportMemories{IDs: []string{memory.ID}})
	check(t, err)
	if !bytes.Contains(exported, []byte("Synthetic integrated confirmed preference")) || acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps`) != models {
		t.Fatal("readonly Goal/export changed model budget or omitted confirmation")
	}
	again, err := s.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
	check(t, err)
	if again["granted"] != false {
		t.Fatal("journey repeated external write")
	}
	check(t, s.auth.DeleteAccount(ctx, user))
	check(t, s.Erase(ctx, user.UserID))
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE user_id=$1 AND body IS NOT NULL`, user.UserID) != 0 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM goals WHERE user_id=$1`, user.UserID) != 0 {
		t.Fatal("erasure retained Goal or visible source/output")
	}
	_, err = s.ExportMemories(ctx, user, ExportMemories{})
	if !errors.Is(err, fault.Unauthorized) {
		t.Fatal("erased account exported memory")
	}
}
