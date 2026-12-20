package product

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"personal-agent/server/internal/fault"
)

func TestNextReplyRecoveryUsesCurrentInputAndMemory(t *testing.T) {
	for _, cause := range []string{"history", "memory"} {
		t.Run(cause, func(t *testing.T) {
			ctx, s, user, _ := fixture(t)
			memory, _, _ := nextConfirmedMemory(t, s, user, "espresso")
			c, err := s.CreateConversation(ctx, user, id())
			check(t, err)
			failed, err := s.Post(ctx, user, c.ID, PostMessage{ClientID: id(), Content: "first question"})
			check(t, err)
			lease, err := s.runtime.Claim(ctx, "agent-shared")
			check(t, err)
			if lease == nil || lease.RunID != failed.RunID {
				t.Fatal("expected question to be claimed")
			}
			check(t, s.runtime.Finish(ctx, *lease, nil, errors.New("interrupted")))
			unpublished, err := s.Post(ctx, user, c.ID, PostMessage{ClientID: id(), Content: "second question"})
			check(t, err)
			work(t, ctx, s, "agent-shared", s.Main)
			_, err = s.pool.Exec(ctx, `UPDATE prepared_outputs SET state='failed' WHERE run_id=$1`, unpublished.RunID)
			check(t, err)

			assertRecovery := func(first, second string) Object {
				t.Helper()
				snapshot, err := s.Snapshot(ctx, user, c.ID, "", "")
				check(t, err)
				runs := snapshot["runs"].([]Object)
				if len(runs) != 2 || runs[0]["recovery"] != second || runs[1]["recovery"] != first {
					t.Fatalf("expected recovery %s then %s, got %v", first, second, runs)
				}
				return snapshot
			}
			page := assertRecovery("retry_reply", "retry_publication")
			if cause == "history" {
				_, err = s.ClearHistory(ctx, user, c.ID, DeleteHistory{Version: page["context_version"].(int64), Through: page["snapshot_seq"].(int64), Key: id()})
				check(t, err)
			} else {
				// Editing even an unrelated preference advances the epoch checked by RetryReply.
				edit := UpdateMemory{Key: id(), Version: memory.Version, Content: "tea"}
				_, err = s.MutateMemory(ctx, user, strings.ToUpper(memory.ID), edit, false)
				check(t, err)
				replay, err := s.MutateMemory(ctx, user, memory.ID, edit, false)
				check(t, err)
				if m := replay.(Memory); m.Content != edit.Content || m.Version != memory.Version+1 {
					t.Fatal("memory edit did not replay across UUID cases")
				}
			}
			assertRecovery("none", "none")
			for _, run := range []string{failed.RunID, unpublished.RunID} {
				if _, err := s.RetryReply(ctx, user, c.ID, run); !errors.Is(err, fault.NotFound) {
					t.Fatalf("retry should reject stale context: %v", err)
				}
			}
		})
	}
}

func TestNextFailedReplyInvalidation(t *testing.T) {
	for _, cause := range []string{"history", "memory", "deadline"} {
		t.Run(cause, func(t *testing.T) {
			ctx, s, user, _ := fixture(t)
			memory, _, _ := nextConfirmedMemory(t, s, user, "synthetic preference")
			conversation, err := s.CreateConversation(ctx, user, id())
			check(t, err)
			_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "earlier message"})
			check(t, err)
			work(t, ctx, s, "agent-shared", s.Main)
			work(t, ctx, s, "control", s.Publish)
			before, err := s.Snapshot(ctx, user, conversation.ID, "", "")
			check(t, err)
			reply, err := s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "synthetic preference"})
			check(t, err)
			work(t, ctx, s, "agent-shared", s.Main)
			if acceptanceCount(t, ctx, s, `SELECT count(*) FROM context_manifests WHERE run_id=$1 AND memory_id=$2`, reply.RunID, memory.ID) != 1 {
				t.Fatal("reply did not read the selected memory")
			}
			_, err = s.pool.Exec(ctx, `UPDATE prepared_outputs SET state='failed' WHERE run_id=$1`, reply.RunID)
			check(t, err)
			page, err := s.Snapshot(ctx, user, conversation.ID, "", "")
			check(t, err)
			switch cause {
			case "history":
				// The newer input remains visible, but its prepared reply used earlier history.
				_, err = s.ClearHistory(ctx, user, conversation.ID, DeleteHistory{Key: id(), Version: page["context_version"].(int64), Through: before["snapshot_seq"].(int64)})
			case "memory":
				_, err = s.MutateMemory(ctx, user, memory.ID, UpdateMemory{Key: id(), Version: memory.Version}, true)
			case "deadline":
				_, err = s.pool.Exec(ctx, `UPDATE prepared_outputs SET deadline=now()-interval '1 second' WHERE run_id=$1`, reply.RunID)
				check(t, err)
				err = s.maintain(ctx)
			}
			check(t, err)
			if acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE run_id=$1 AND body IS NOT NULL`, reply.RunID) != 0 {
				t.Error("invalid reply body survived")
			}
			_, err = s.RetryReply(ctx, user, conversation.ID, reply.RunID)
			if !errors.Is(err, fault.Conflict) && !errors.Is(err, fault.NotFound) {
				t.Fatalf("invalid reply was retryable: %v", err)
			}
		})
	}
}

func TestNextFailedReminderInvalidation(t *testing.T) {
	for _, cause := range []string{"history", "edit", "edit_after_compute_failure", "task_expired"} {
		t.Run(cause, func(t *testing.T) {
			ctx, s, user, device := fixture(t)
			conversation, err := s.CreateConversation(ctx, user, id())
			check(t, err)
			if cause == "history" {
				_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "earlier message"})
				check(t, err)
				work(t, ctx, s, "agent-shared", s.Main)
				work(t, ctx, s, "control", s.Publish)
			}
			task := acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
			cfg := acceptanceConfig(t, ctx, s, device)
			acceptanceReceipt(t, ctx, s, device, cfg, 1, "running")
			now := time.Now().UTC()
			_, err = s.Ingest(ctx, device, []DeviceEvent{{ID: id(), Watch: cfg.Upserts[0].ID, Revision: cfg.Revision, At: now.UnixMilli(),
				Window: now.Format("2006-01-02"), Data: Object{"matched": true}}})
			check(t, err)
			work(t, ctx, s, "control", s.Dispatch)
			action := "retry_publication"
			if cause == "edit_after_compute_failure" {
				action = "retry_compute"
				lease, err := s.runtime.Claim(ctx, "agent-shared")
				check(t, err)
				if lease == nil {
					t.Fatal("missing reminder run")
				}
				check(t, s.runtime.Finish(ctx, *lease, nil, errors.New("synthetic reminder failure")))
			} else {
				work(t, ctx, s, "agent-shared", s.EventRun)
				_, err = s.pool.Exec(ctx, `UPDATE prepared_outputs SET state='failed' WHERE run_id=(SELECT active_run_id FROM tasks WHERE id=$1)`, task)
				check(t, err)
			}
			check(t, s.maintain(ctx))
			item, err := s.Task(ctx, user, task)
			check(t, err)
			if !slices.Contains(item.Detail.Actions, action) {
				t.Fatalf("valid %s missing", action)
			}
			switch cause {
			case "task_expired":
				// Between expiry and the maintenance tick the task can still be open.
				_, err = s.pool.Exec(ctx, `UPDATE tasks SET expires_at=now()-interval '1 second' WHERE id=$1`, task)
			case "history":
				page, e := s.Snapshot(ctx, user, conversation.ID, "", "")
				check(t, e)
				_, err = s.ClearHistory(ctx, user, conversation.ID, DeleteHistory{Version: page["context_version"].(int64), Through: page["snapshot_seq"].(int64), Key: id()})
			default:
				_, err = s.TaskIntent(ctx, user, task, UpdateTask{Version: item.Version, Command: "update", Key: id(), Changes: json.RawMessage(`{"instruction":"new instruction"}`)})
			}
			check(t, err)
			item, err = s.Task(ctx, user, task)
			check(t, err)
			if item.Intent != "active" || item.Instruction == "" || slices.Contains(item.Detail.Actions, "retry_publication") || slices.Contains(item.Detail.Actions, "retry_compute") {
				t.Errorf("unexpected reminder actions after invalidation: %v", item.Detail.Actions)
			}
			for _, mode := range []string{"publish", "compute"} {
				_, err = s.RetryTask(ctx, user, task, *item.Occurrence, RetryTask{Version: item.Version, Mode: mode, Key: id()})
				if !errors.Is(err, fault.Conflict) {
					t.Errorf("invalid reminder %s accepted: %v", mode, err)
				}
			}
		})
	}
}
