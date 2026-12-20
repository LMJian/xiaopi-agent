package product

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
	"personal-agent/server/internal/testutil"
)

func TestNextActivityPageAndErasure(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = s.Activities(canceled, user, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read became an empty page: %v", err)
	}
	if _, err = s.Activities(ctx, user, "invalid"); err != fault.Invalid {
		t.Fatalf("accepted invalid cursor: %v", err)
	}
	expected := map[string]string{}
	for i := 0; i < 34; i++ {
		r, err := s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "activity-secret-text"})
		check(t, err)
		expected[r.RunID] = r.UserMessageID
	}
	page, err := s.Activities(ctx, user, "")
	check(t, err)
	cursor := page["next_cursor"].(string)
	for i, n := range []int{32, 2} {
		if i == 1 {
			page, err = s.Activities(ctx, user, cursor)
			check(t, err)
		}
		items := page["items"].([]Object)
		if len(items) != n {
			t.Fatal("activity page size", len(items))
		}
		raw, err := json.Marshal(page)
		check(t, err)
		if strings.Contains(string(raw), "activity-secret-text") {
			t.Fatal("leaked body")
		}
		for _, v := range items {
			run := v["run_id"].(string)
			if v["conversation_id"] != conv.ID || expected[run] != *v["message_id"].(*string) {
				t.Fatal("incorrect locator or duplicate")
			}
			delete(expected, run)
		}
	}
	if len(expected) != 0 || page["next_cursor"] != nil {
		t.Fatal("pagination incomplete")
	}
	email := id() + "@example.invalid"
	_, err = testutil.CreateAccount(ctx, s.auth.Pool, email)
	check(t, err)
	login, err := testutil.SignIn(ctx, s.auth.Pool, email)
	check(t, err)
	other, err := s.auth.Authenticate(ctx, login["access_token"].(string))
	check(t, err)
	page, err = s.Activities(ctx, other, cursor)
	check(t, err)
	if len(page["items"].([]Object)) != 0 {
		t.Fatal("cross-account cursor")
	}
	var version, seq int64
	check(t, s.pool.QueryRow(ctx, "SELECT context_version,event_seq FROM conversations WHERE id=$1", conv.ID).Scan(&version, &seq))
	_, err = s.ClearHistory(ctx, user, conv.ID, DeleteHistory{Version: version, Through: seq, Key: id()})
	check(t, err)
	page, err = s.Activities(ctx, user, "")
	check(t, err)
	if len(page["items"].([]Object)) != 0 {
		t.Fatal("old conversation still reachable")
	}
}

func publishedSuggestion(t *testing.T, ctx context.Context, s *Service, user, device Session) Message {
	t.Helper()
	settings := TopicSettings{Enabled: true, Scopes: []string{"tasks.completed", "memories.user_explicit"}, Zone: "UTC", Cooldown: 7200}
	topic, err := s.SetTopic(ctx, user, topicKey, settings)
	check(t, err)
	nextCompletedCalendar(t, s, user, device)
	_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second' WHERE task_id=$1`, topic.ID)
	check(t, err)
	check(t, s.scheduleTopic(ctx, user.UserID, topic.ID))
	work(t, ctx, s, "agent-shared", s.Proactive)
	_, err = s.pool.Exec(ctx, `UPDATE jobs SET available_at=now()-interval '1 second' WHERE state='queued'
        AND run_id=(SELECT active_run_id FROM tasks WHERE id=$1)`, topic.ID)
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Proactive)
	feed, err := s.Activities(ctx, user, "")
	check(t, err)
	var pending bool
	for _, row := range feed["items"].([]Object) {
		if row["kind"] == proactiveProfile && row["state"] == "running" {
			pending = true
		}
	}
	if !pending {
		t.Fatal("unpublished suggestion disappeared from activity feed")
	}
	work(t, ctx, s, "control", s.Publish)
	page, err := s.Suggestions(ctx, user, "")
	check(t, err)
	items := page["items"].([]Message)
	if len(items) != 1 || items[0].Candidate == nil {
		t.Fatal("expected one published suggestion")
	}
	return items[0]
}

func TestNextQuotedSuggestionIsScopedAndRechecked(t *testing.T) {
	ctx, s, user, device := fixture(t)
	suggestion := publishedSuggestion(t, ctx, s, user, device)
	conversation, message := suggestion.Conversation, suggestion.ID
	in := PostMessage{ClientID: id(), Content: "when?", SuggestionID: message}
	wrong, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	if _, err = s.Post(ctx, user, wrong.ID, in); err != fault.NotFound {
		t.Fatal("cross conversation", err)
	}
	accepted, err := s.Post(ctx, user, conversation, in)
	check(t, err)
	current, err := s.Message(ctx, user, conversation, accepted.UserMessageID)
	check(t, err)
	if current.ReplyTo == nil || *current.ReplyTo != message || current.Text != in.Content {
		t.Fatal("missing source or copied text")
	}
	lease := jobs.Lease{UserID: user.UserID, RunID: accepted.RunID}
	msgs, _, _, err := s.mainContext(ctx, lease, conversation, current.ID, current.Seq, nil)
	check(t, err)
	if !strings.Contains(msgs[len(msgs)-2].Content, suggestion.Text) || msgs[len(msgs)-1].Content != "when?" {
		t.Fatal("quote not delivered as background")
	}
	work(t, ctx, s, "agent-shared", s.Main)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE run_id=$1 AND state='pending'`, accepted.RunID) != 1 {
		t.Fatal("follow-up was not prepared")
	}
	queued, err := s.Post(ctx, user, conversation, PostMessage{ClientID: id(), Content: "another question", SuggestionID: message})
	check(t, err)
	_, err = s.TopicFeedback(ctx, user, topicKey, Feedback{
		Kind: "too_frequent", Key: id(), Candidate: *suggestion.Candidate, Message: message,
	})
	check(t, err)
	if acceptanceCount(t, ctx, s, "SELECT count(*) FROM runs WHERE id=$1 AND state='queued'", queued.RunID) != 1 ||
		acceptanceCount(t, ctx, s, "SELECT count(*) FROM prepared_outputs WHERE run_id=$1 AND state='pending'", accepted.RunID) != 1 {
		t.Fatal("frequency feedback interrupted a user-initiated question")
	}
	topic, err := loadTopic(ctx, s.pool, user.UserID)
	check(t, err)
	_, err = s.SetTopic(ctx, user, topicKey, TopicSettings{Version: topic.Version, Enabled: false, Scopes: topic.Scopes, Zone: topic.Zone, Cooldown: topic.Cooldown})
	check(t, err)
	if acceptanceCount(t, ctx, s, "SELECT count(*) FROM runs WHERE id=$1 AND state='canceled'", queued.RunID) != 1 {
		t.Fatal("queued followup survived revoked grant")
	}
	if _, _, _, err = s.mainContext(ctx, lease, conversation, current.ID, current.Seq, nil); err == nil {
		t.Fatal("revoked reference still usable")
	}
	work(t, ctx, s, "control", s.Publish)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE run_id=$1 AND state='suppressed' AND body IS NULL`, accepted.RunID) != 1 {
		t.Fatal("withdrawn reply remained publishable")
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'`, accepted.RunID) != 0 {
		t.Fatal("revoked reply was published")
	}
	replay, err := s.Post(ctx, user, conversation, in)
	check(t, err)
	if replay != accepted {
		t.Fatal("duplicate acceptance")
	}
	in.ClientID = id()
	if _, err = s.Post(ctx, user, conversation, in); err != fault.NotFound {
		t.Fatal("revoked reference accepted", err)
	}
}

func TestNextQuotedSuggestionRetryRequiresActiveSource(t *testing.T) {
	ctx, s, user, device := fixture(t)
	suggestion := publishedSuggestion(t, ctx, s, user, device)
	conv := suggestion.Conversation
	accepted, err := s.Post(ctx, user, conv, PostMessage{ClientID: id(), Content: "when?", SuggestionID: suggestion.ID})
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil || lease.RunID != accepted.RunID {
		t.Fatal("missing quoted run")
	}
	check(t, s.runtime.Finish(ctx, *lease, nil, errors.New("synthetic interruption")))
	assertRecovery := func(want string) {
		t.Helper()
		snapshot, err := s.Snapshot(ctx, user, conv, "", "")
		check(t, err)
		for _, run := range snapshot["runs"].([]Object) {
			if run["run_id"] == accepted.RunID && run["recovery"] == want {
				return
			}
		}
		t.Fatalf("expected follow-up recovery %q", want)
	}
	assertRecovery("retry_reply")
	_, err = s.TopicFeedback(ctx, user, topicKey, Feedback{Kind: "stop_topic", Key: id(), Candidate: *suggestion.Candidate, Message: suggestion.ID})
	check(t, err)
	assertRecovery("none")
	if _, err = s.RetryReply(ctx, user, conv, accepted.RunID); !errors.Is(err, fault.Conflict) {
		t.Fatal("retried a question after source revocation", err)
	}
}

func TestNextQuotedSuggestionRevokedMemoryCancelsApproval(t *testing.T) {
	ctx, s, user, device := fixture(t)
	memory, _, _ := nextConfirmedMemory(t, s, user, "espresso")
	suggestion := publishedSuggestion(t, ctx, s, user, device)
	accepted, err := s.Post(ctx, user, suggestion.Conversation, PostMessage{
		ClientID: id(), Content: "TEST_CALENDAR 「synthetic appointment」 2027-01-04 14:00–14:10 UTC", SuggestionID: suggestion.ID,
	})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	if acceptanceCount(t, ctx, s, "SELECT count(*) FROM context_manifests WHERE run_id=$1", accepted.RunID) != 0 ||
		acceptanceCount(t, ctx, s, "SELECT count(*) FROM context_manifests WHERE run_id=$1 AND memory_id=$2", *suggestion.SourceRun, memory.ID) != 1 {
		t.Fatal("expected only the original suggestion to use the saved preference directly")
	}
	page, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	pending := page["items"].([]Approval)
	if len(pending) != 1 {
		t.Fatal("expected an approval from the quoted question")
	}
	_, err = s.MutateMemory(ctx, user, memory.ID, UpdateMemory{Version: memory.Version, Key: id()}, true)
	check(t, err)
	acceptanceState(t, ctx, s, user, pending[0].Operation, "canceled")
	if _, err = s.Decide(ctx, user, pending[0].ID, Decision{Version: pending[0].Version, Choice: "allow", Key: id()}); !errors.Is(err, fault.Conflict) {
		t.Fatal("approval survived an indirect memory withdrawal", err)
	}
}
