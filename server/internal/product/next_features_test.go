package product

import (
	"errors"
	"slices"
	"testing"
	"time"

	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/testutil"
)

func TestNextAttentionIncludesLateResultsAndBoundsScans(t *testing.T) {
	ctx, s, user, device := fixture(t)
	completed := nextCompletedCalendar(t, s, user, device)
	_, err := s.pool.Exec(ctx, `UPDATE tool_operations SET disputed=true WHERE id=$1`, *completed.OperationID)
	check(t, err)
	// A full scan budget of waiting reminders precedes the disputed result.
	_, err = s.pool.Exec(ctx, `INSERT INTO tasks(id,user_id,conversation_id,creation_operation_id,kind,goal_kind,expires_at)
	    SELECT gen_random_uuid(),$1,$2,gen_random_uuid(),'scheduled','notify',now()+interval '1 day'
	    FROM generate_series(1,$3::int)`, user.UserID, completed.Conversation, 4*pageSize)
	check(t, err)
	page, err := s.Tasks(ctx, user, "", "attention")
	check(t, err)
	cursor, ok := page["next_cursor"].(string)
	if !ok || cursor == "" || len(page["items"].([]Task)) != 0 {
		t.Fatal("sparse page did not advance within the scan budget")
	}
	page, err = s.Tasks(ctx, user, cursor, "attention")
	check(t, err)
	items := page["items"].([]Task)
	if len(items) != 1 || items[0].ID != completed.ID || items[0].Detail.Stage != "needs_reconciliation" || page["next_cursor"] != nil {
		t.Fatal("completed task requiring reconciliation was skipped")
	}
	// The disputed calendar above correctly blocks a second proposal with the
	// same arguments. Keep the pending approval independent of that operation.
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	_, err = s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "TEST_CALENDAR 「synthetic appointment」 2027-01-03 20:00–20:05 UTC"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	approvals, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	pending := approvals["items"].([]Approval)
	if len(pending) != 1 {
		t.Fatalf("expected one calendar approval, got %d", len(pending))
	}
	approval := pending[0]
	page, err = s.Tasks(ctx, user, "", "attention")
	check(t, err)
	items = page["items"].([]Task)
	if len(items) != 1 || !slices.Contains(items[0].Detail.Actions, "open_approval") ||
		items[0].Detail.Latest.ApprovalID == nil || *items[0].Detail.Latest.ApprovalID != approval.ID {
		t.Fatal("attention did not reuse the pending approval action")
	}
	if !needsAttention(&TaskDetail{Stage: "failed", Actions: []string{"retry_compute"}}) ||
		needsAttention(&TaskDetail{Stage: "failed", Actions: []string{"review"}}) {
		t.Fatal("only recoverable computation failures should require action")
	}
}

func TestNextGoalProgressResultKinds(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conv, _, approval := acceptanceCalendar(t, ctx, s, user)
	page, err := s.Tasks(ctx, user, "", "attention")
	check(t, err)
	calendar := page["items"].([]Task)[0]
	reminder := acceptanceReminder(t, ctx, s, user, device, conv.ID, acceptanceStepRule)
	goal, err := s.CreateGoal(ctx, user, CreateGoal{Kind: "weekly_review", Zone: "UTC", Key: id(),
		Progress: &GoalProgressInput{Title: "合成目标", WeeklyTarget: 3}})
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE goal_review_windows SET starts_at=now()-interval '1 day' WHERE goal_id=$1 AND week_no=1`, goal.ID)
	check(t, err)
	ids := []string{calendar.ID, reminder}
	goal, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Version: goal.Version, Command: "set_tasks", TaskIDs: &ids, Key: id()})
	check(t, err)
	at := time.Now().Add(-time.Second).UnixMilli()
	goal, err = s.UpdateGoal(ctx, user, goal.ID, UpdateGoal{Version: goal.Version, Command: "record_progress", OccurredAt: &at, Key: id()})
	check(t, err)
	cmd := acceptanceCommand(t, ctx, s, user, device, approval)
	_, err = s.StartCommand(ctx, device, cmd.ID, CommandStart{Operation: cmd.Operation, Digest: cmd.Digest})
	check(t, err)
	_, err = s.Result(ctx, device, cmd.ID, CommandResult{Operation: cmd.Operation, Digest: cmd.Digest, State: "succeeded", Result: Object{"verified": true}, Key: id()})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	cfg := acceptanceConfig(t, ctx, s, device)
	acceptanceReceipt(t, ctx, s, device, cfg, 1, "running")
	now := time.Now().UTC()
	_, err = s.Ingest(ctx, device, []DeviceEvent{{ID: id(), Watch: cfg.Upserts[0].ID, Revision: cfg.Revision, At: now.UnixMilli(),
		Window: now.Format("2006-01-02"), Data: Object{"matched": true}}})
	check(t, err)
	work(t, ctx, s, "control", s.Dispatch)
	work(t, ctx, s, "agent-shared", s.EventRun)
	work(t, ctx, s, "control", s.Publish)
	goal, err = s.Goal(ctx, user, goal.ID)
	check(t, err)
	entries := *goal.Windows[0].ProgressEntries
	if len(entries) != 3 || entries[0].Source != "manual" || entries[0].TaskResultKind != "" ||
		entries[1].TaskResultKind != "calendar_succeeded" || entries[2].TaskResultKind != "reminder_published" {
		t.Fatalf("incorrect progress sources: %+v", entries)
	}
}

func TestNextMessageMemoryReferencesRespectVersionAndVisibility(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	original, _, _ := nextConfirmedMemory(t, s, user, "synthetic espresso preference")
	second, _, source := nextConfirmedMemory(t, s, user, "synthetic mocha preference")
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	post, err := s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "synthetic preference"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	page, err := s.Snapshot(ctx, user, conv.ID, "", "")
	check(t, err)
	reply := page["messages"].([]Message)[1]
	refs, err := s.MessageMemoryReferences(ctx, user, conv.ID, reply.ID)
	check(t, err)
	if len(refs.Items) != 2 || refs.HasUnavailable {
		t.Fatal("expected both selected preferences")
	}
	address := id() + "@example.invalid"
	_, err = testutil.CreateAccount(ctx, s.pool, address)
	check(t, err)
	login, err := testutil.SignIn(ctx, s.pool, address)
	check(t, err)
	other, err := s.auth.Authenticate(ctx, login["access_token"].(string))
	check(t, err)
	if _, err = s.MessageMemoryReferences(ctx, other, conv.ID, reply.ID); !errors.Is(err, fault.NotFound) {
		t.Fatal("other account read message references")
	}
	if _, err = s.MessageMemoryReferences(ctx, user, conv.ID, post.UserMessageID); !errors.Is(err, fault.NotFound) {
		t.Fatal("user message exposed the run's preferences")
	}
	_, err = s.MutateMemory(ctx, user, original.ID, UpdateMemory{Version: original.Version, Key: id(), Content: "replacement content"}, false)
	check(t, err)
	refs, err = s.MessageMemoryReferences(ctx, user, conv.ID, reply.ID)
	check(t, err)
	if !refs.HasUnavailable || len(refs.Items) != 1 || refs.Items[0] != (MemoryReference{ID: second.ID, Version: second.Version, Content: second.Content}) {
		t.Fatal("an edited preference leaked or hid an unrelated current preference")
	}
	_, err = s.pool.Exec(ctx, `UPDATE messages SET body=NULL WHERE id=$1`, source)
	check(t, err)
	refs, err = s.MessageMemoryReferences(ctx, user, conv.ID, reply.ID)
	check(t, err)
	if !refs.HasUnavailable || len(refs.Items) != 0 {
		t.Fatal("hidden source remained readable")
	}
	_, err = s.ClearHistory(ctx, user, conv.ID, DeleteHistory{Key: id(), Version: page["context_version"].(int64), Through: page["snapshot_seq"].(int64)})
	check(t, err)
	if _, err = s.MessageMemoryReferences(ctx, user, conv.ID, reply.ID); !errors.Is(err, fault.NotFound) {
		t.Fatal("cleared reply still exposed references")
	}
}

func TestNextTopicDisputedCalendarExcludedBeforePublication(t *testing.T) {
	ctx, s, user, device := fixture(t)
	task := nextCompletedCalendar(t, s, user, device)
	topic, err := s.SetTopic(ctx, user, topicKey, TopicSettings{Enabled: true, Zone: "UTC", Cooldown: 7200, Scopes: []string{"tasks.completed"}})
	check(t, err)
	preview, err := s.PreviewTopic(ctx, user)
	check(t, err)
	if preview.CompletedTasks != 1 || preview.Reason != "eligible" {
		t.Fatal("successful calendar task missing from the preview")
	}
	_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second' WHERE task_id=$1`, topic.ID)
	check(t, err)
	check(t, s.scheduleTopic(ctx, user.UserID, topic.ID))
	work(t, ctx, s, "agent-shared", s.Proactive)
	_, err = s.pool.Exec(ctx, `UPDATE jobs SET available_at=now()-interval '1 second' WHERE state='queued'
		AND run_id=(SELECT active_run_id FROM tasks WHERE id=$1)`, topic.ID)
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Proactive)

	// The original phone disputes the only fact after review but before publication.
	var command, digest string
	check(t, s.pool.QueryRow(ctx, `SELECT c.id::text,o.arguments_digest FROM device_commands c
		JOIN tool_operations o ON o.id=c.operation_id WHERE c.operation_id=$1`, *task.OperationID).Scan(&command, &digest))
	op, err := s.Result(ctx, device, command, CommandResult{Operation: *task.OperationID, Digest: digest,
		State: "failed", Result: Object{"status": "failed"}, Key: id()})
	check(t, err)
	if !op.Disputed {
		t.Fatal("conflicting receipt did not mark the calendar task disputed")
	}
	work(t, ctx, s, "control", s.Publish)
	preview, err = s.PreviewTopic(ctx, user)
	check(t, err)
	if preview.Reason != "no_evidence" || preview.CompletedTasks != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM candidates WHERE task_id=$1 AND state='suppressed'`, topic.ID) != 1 {
		t.Fatal("disputed calendar result remained eligible for a suggestion")
	}
}

func TestNextTopicPreviewAndPublishedMemoryReferences(t *testing.T) {
	ctx, s, user, device := fixture(t)
	preview := func(reason string, tasks, preferences int) TopicPreview {
		t.Helper()
		result, err := s.PreviewTopic(ctx, user)
		check(t, err)
		if result.Key != topicKey || result.Reason != reason || result.CompletedTasks != tasks || result.Preferences != preferences {
			t.Fatalf("expected %s with %d tasks and %d preferences, got %+v", reason, tasks, preferences, result)
		}
		return result
	}
	preview("disabled", 0, 0)
	setting := TopicSettings{Enabled: true, Zone: "UTC", Cooldown: 7200, Scopes: []string{"memories.user_explicit"}}
	topic, err := s.SetTopic(ctx, user, topicKey, setting)
	check(t, err)
	nextCompletedCalendar(t, s, user, device)
	preview("no_evidence", 0, 0) // Completed tasks are outside the current grant.
	memory, _, _ := nextConfirmedMemory(t, s, user, "synthetic preference")
	setting.Version, setting.Scopes = topic.Version, []string{"tasks.completed", "memories.user_explicit"}
	topic, err = s.SetTopic(ctx, user, topicKey, setting)
	check(t, err)
	activity := func() int {
		return acceptanceCount(t, ctx, s, `SELECT (SELECT count(*) FROM runs)+(SELECT count(*) FROM jobs)+
			(SELECT count(*) FROM candidates)+(SELECT count(*) FROM model_steps)+(SELECT count(*) FROM context_manifests)`)
	}
	before := activity()
	first := preview("eligible", 1, 1)
	if first.NextDue == nil || first.Version != topic.Version || first.CooldownUntil != nil {
		t.Fatal("preview did not reflect the saved schedule")
	}
	model := s.model
	s.model = nil
	preview("model_unavailable", 1, 1)
	s.model = model
	now := time.Now().UTC()
	_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET quiet_start=$2,quiet_end=$3 WHERE task_id=$1`,
		topic.ID, now.Add(-time.Hour).Format("15:04"), now.Add(time.Hour).Format("15:04"))
	check(t, err)
	quiet := preview("quiet_hours", 1, 1)
	if activity() != before || quiet.NextDue == nil || *quiet.NextDue != *first.NextDue {
		t.Fatal("preview started work or moved the schedule")
	}
	_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET quiet_start='',quiet_end='',next_due=now()-interval '1 second' WHERE task_id=$1`, topic.ID)
	check(t, err)
	check(t, s.scheduleTopic(ctx, user.UserID, topic.ID))
	preview("in_progress", 1, 1)
	work(t, ctx, s, "agent-shared", s.Proactive)
	_, err = s.pool.Exec(ctx, `UPDATE jobs SET available_at=now()-interval '1 second' WHERE state='queued'
		AND run_id=(SELECT active_run_id FROM tasks WHERE id=$1)`, topic.ID)
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Proactive)
	work(t, ctx, s, "control", s.Publish)
	if preview("cooldown", 1, 1).CooldownUntil == nil {
		t.Fatal("missing publication cooldown")
	}
	_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET last_publish=now()-interval '1 day' WHERE task_id=$1`, topic.ID)
	check(t, err)
	latest := preview("duplicate", 1, 1)
	page, err := s.Suggestions(ctx, user, "")
	check(t, err)
	suggestion := page["items"].([]Message)[0]
	refs, err := s.MessageMemoryReferences(ctx, user, suggestion.Conversation, suggestion.ID)
	check(t, err)
	if len(refs.Items) != 1 || refs.Items[0].ID != memory.ID || refs.HasUnavailable {
		t.Fatal("published suggestion lost its preference")
	}
	var grant string
	check(t, s.pool.QueryRow(ctx, `SELECT grant_id::text FROM topic_settings WHERE task_id=$1`, topic.ID).Scan(&grant))
	_, err = s.RevokeGrant(ctx, user, grant, Decision{Version: latest.Version, Key: id()})
	check(t, err)
	disabled := preview("disabled", 0, 0)
	for _, phase := range []string{"revocation", "reauthorization"} {
		if phase == "reauthorization" {
			setting.Version = disabled.Version
			_, err = s.SetTopic(ctx, user, topicKey, setting)
			check(t, err)
		}
		refs, err = s.MessageMemoryReferences(ctx, user, suggestion.Conversation, suggestion.ID)
		check(t, err)
		if !refs.HasUnavailable || len(refs.Items) != 0 {
			t.Fatalf("old suggestion exposed preferences after %s", phase)
		}
	}
}
