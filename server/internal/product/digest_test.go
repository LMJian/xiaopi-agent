package product

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/testutil"
)

func digestSource(t *testing.T, ctx context.Context, s *Service, p Session, first string) string {
	t.Helper()
	c, err := s.CreateConversation(ctx, p, id())
	check(t, err)
	addDigestSourceText(t, ctx, s, p, c.ID, first)
	return c.ID
}

func addDigestSourceText(t *testing.T, ctx context.Context, s *Service, p Session, cid, text string) {
	t.Helper()
	msg, err := s.Post(ctx, p, cid, PostMessage{ClientID: id(), Content: text})
	check(t, err)
	check(t, s.CancelRun(ctx, p, msg.RunID, 1))
}

func TestConversationDigestOrdinarySnapshot(t *testing.T) {
	ctx, s, p, _ := fixture(t)
	ordinary := digestSource(t, ctx, s, p, "普通对话")
	snapshot, err := s.Snapshot(ctx, p, ordinary, "", "")
	check(t, err)
	if _, exists := snapshot["digest_source_count"]; exists {
		t.Fatal("ordinary conversation acquired a digest binding")
	}
	items, err := s.Conversations(ctx, p, "")
	check(t, err)
	list := items["items"].([]Conversation)
	if len(list) != 1 || list[0].ID != ordinary || list[0].Preview != "普通对话" {
		t.Fatal("ordinary conversation changed")
	}
	encoded, err := json.Marshal(list)
	check(t, err)
	if strings.Contains(string(encoded), "digest_source_count") {
		t.Fatal("empty binding changed the list response")
	}
}

func TestConversationDigestBoundedInput(t *testing.T) {
	ctx, s, p, _ := fixture(t)
	request := CreateDigest{Conversation: id(), ClientID: id(), Content: strings.Repeat("📖", 500)}
	for range 3 {
		source := digestSource(t, ctx, s, p, "outside-window")
		request.Sources = append(request.Sources, source)
		for range 6 {
			addDigestSourceText(t, ctx, s, p, source, strings.Repeat("<", 400)+"outside-excerpt")
		}
	}
	tooLong := request
	tooLong.Content += "x"
	if _, err := s.CreateDigest(ctx, p, tooLong); !errors.Is(err, fault.Invalid) {
		t.Fatalf("oversized instruction accepted: %v", err)
	}
	accepted, err := s.CreateDigest(ctx, p, request)
	check(t, err)
	var encryptedSize int
	check(t, s.pool.QueryRow(ctx, `SELECT octet_length(body) FROM messages WHERE id=$1`, accepted["user_message_id"]).Scan(&encryptedSize))
	if encryptedSize <= len(request.Content) || encryptedSize > len(request.Content)+64 {
		t.Fatalf("unexpected encrypted message size %d", encryptedSize)
	}
	transport := s.model.http.Transport
	s.model.http.Transport = responseFixture(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		check(t, err)
		if len(raw) > 65536 || strings.Contains(string(raw), "outside-") || strings.Count(string(raw), "/user]") != 18 {
			t.Fatalf("invalid excerpt bounds in %d-byte request", len(raw))
		}
		req.Body = io.NopCloser(strings.NewReader(string(raw)))
		return transport.RoundTrip(req)
	})
	work(t, ctx, s, "agent-shared", s.Digest)
	work(t, ctx, s, "control", s.Publish)
}

func TestConversationDigestSecondSourceFailureRollsBack(t *testing.T) {
	ctx, s, p, _ := fixture(t)
	request := CreateDigest{Conversation: id(), ClientID: id(), Content: "列出待办",
		Sources: []string{digestSource(t, ctx, s, p, "first"), digestSource(t, ctx, s, p, "second")}}
	restore := acceptanceFault(t, "conversation_digest_sources", "BEFORE", "INSERT", "NEW.position=2")
	_, err := s.CreateDigest(ctx, p, request)
	if err == nil || !strings.Contains(err.Error(), "injected acceptance failure") {
		t.Fatalf("second source error lost: %v", err)
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM conversations WHERE id=$1`, request.Conversation) != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM conversation_digest_sources`) != 0 {
		t.Fatal("partial digest survived the failed request")
	}
	restore()
	_, err = s.CreateDigest(ctx, p, request)
	check(t, err)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM conversation_digest_sources WHERE conversation_id=$1`, request.Conversation) != 2 {
		t.Fatal("retry did not bind both sources")
	}
}

func TestConversationDigestScopeAndReplay(t *testing.T) {
	ctx, s, p, device := fixture(t)
	a := digestSource(t, ctx, s, p, "first")
	b := digestSource(t, ctx, s, p, "second")
	empty, err := s.CreateConversation(ctx, p, id())
	check(t, err)
	request := CreateDigest{Conversation: id(), ClientID: id(), Sources: []string{a, b}, Content: "列出待办"}
	for _, ids := range [][]string{nil, {a, a}, {a, strings.ToUpper(a)}, {empty.ID}, {request.Conversation}, {a, b, id(), id()}} {
		bad := request
		bad.Sources = ids
		if _, err := s.CreateDigest(ctx, p, bad); !errors.Is(err, fault.Invalid) {
			t.Fatalf("invalid sources: %v", err)
		}
	}
	foreign, err := testutil.SignIn(ctx, s.pool, id()+"@example.invalid")
	check(t, err)
	other, err := s.auth.Authenticate(ctx, foreign["access_token"].(string))
	check(t, err)
	if _, err = s.CreateDigest(ctx, other, request); !errors.Is(err, fault.NotFound) {
		t.Fatalf("foreign source: %v", err)
	}
	accepted, err := s.CreateDigest(ctx, p, request)
	check(t, err)
	replay, err := s.CreateDigest(ctx, p, request)
	check(t, err)
	if accepted["run_id"] != replay["run_id"] || accepted["user_message_id"] != replay["user_message_id"] {
		t.Fatal("duplicate digest")
	}
	if _, err = s.Post(ctx, p, request.Conversation, PostMessage{ClientID: request.ClientID, Content: request.Content}); !errors.Is(err, fault.Conflict) {
		t.Fatalf("ordinary post collision: %v", err)
	}
	changed := request
	changed.Sources = []string{a}
	if _, err = s.CreateDigest(ctx, p, changed); !errors.Is(err, fault.Conflict) {
		t.Fatalf("source substitution: %v", err)
	}
	changed.Conversation = empty.ID
	if _, err = s.CreateDigest(ctx, p, changed); !errors.Is(err, fault.Conflict) {
		t.Fatalf("reused ordinary conversation: %v", err)
	}
	changed.Conversation = id()
	changed.Sources = []string{request.Conversation}
	if _, err = s.CreateDigest(ctx, p, changed); !errors.Is(err, fault.Invalid) {
		t.Fatalf("nested digest: %v", err)
	}
	for _, bad := range []PostMessage{{Content: strings.Repeat("字", 501), ClientID: id()}, {Content: "execute", ClientID: id(), TargetTask: id()}} {
		if _, err = s.Post(ctx, p, request.Conversation, bad); !errors.Is(err, fault.Invalid) {
			t.Fatalf("invalid follow-up: %v", err)
		}
	}
	snap, err := s.Snapshot(ctx, p, request.Conversation, "", "")
	check(t, err)
	if snap["digest_source_count"] != 2 || len(snap["messages"].([]Message)) != 1 {
		t.Fatal("digest scope or atomic replay lost")
	}
	_, err = s.CreateTask(ctx, p, CreateTask{
		Key: id(), Kind: "scheduled", Goal: "notify", Instruction: "synthetic reminder",
		Conversation: request.Conversation, Device: device.DeviceID, Expires: time.Now().Add(time.Hour).UnixMilli(),
		Schedule: &ScheduleInput{Zone: "UTC", First: time.Now().Add(time.Minute).UnixMilli(), Recurrence: "once"},
	})
	if !errors.Is(err, fault.NotFound) {
		t.Fatalf("read-only conversation accepted a reminder: %v", err)
	}
}

func TestConversationDigestReadOnlyAndHistory(t *testing.T) {
	ctx, s, p, _ := fixture(t)
	source := digestSource(t, ctx, s, p, "outside-window")
	for range 6 {
		addDigestSourceText(t, ctx, s, p, source, "selected-text")
	}
	request := CreateDigest{Conversation: id(), ClientID: id(), Sources: []string{source}, Content: "list items"}
	old, err := s.CreateDigest(ctx, p, request)
	check(t, err)
	first, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if first == nil || first.RunID != old["run_id"] || first.Profile != digestProfile {
		t.Fatal("missing background run")
	}
	addDigestSourceText(t, ctx, s, p, source, "later-text")
	next, err := s.Post(ctx, p, request.Conversation, PostMessage{ClientID: id(), Content: "group by priority"})
	check(t, err)
	if err := s.runtime.CheckLease(ctx, *first); !errors.Is(err, agent.ErrStale) {
		t.Fatalf("stale worker retained lease: %v", err)
	}
	transport := s.model.http.Transport
	s.model.http.Transport = responseFixture(func(req *http.Request) (*http.Response, error) {
		raw, e := io.ReadAll(req.Body)
		if e != nil {
			return nil, e
		}
		wire := string(raw)
		if len(raw) > 65536 || strings.Contains(wire, `"tools"`) || strings.Contains(wire, `"stream":true`) || strings.Count(wire, "selected-text") != 6 ||
			strings.Contains(wire, "later-text") || strings.Contains(wire, "outside-window") || !strings.Contains(wire, request.Content) || !strings.Contains(wire, "group by priority") {
			t.Fatal("digest exceeded selected read-only context")
		}
		req.Body = io.NopCloser(strings.NewReader(wire))
		return transport.RoundTrip(req)
	})
	work(t, ctx, s, "agent-shared", s.Digest)
	work(t, ctx, s, "control", s.Publish)
	published, err := s.Snapshot(ctx, p, request.Conversation, "", "")
	check(t, err)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant' AND body IS NOT NULL`, next.RunID) != 1 {
		t.Fatal("digest publication missing")
	}
	_, err = s.Post(ctx, p, request.Conversation, PostMessage{ClientID: id(), Content: "revise"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Digest)
	sourceSnap, err := s.Snapshot(ctx, p, source, "", "")
	check(t, err)
	_, err = s.ClearHistory(ctx, p, source, DeleteHistory{Key: id(), Through: sourceSnap["snapshot_seq"].(int64), Version: sourceSnap["context_version"].(int64)})
	check(t, err)
	work(t, ctx, s, "control", s.Publish)
	_, err = s.Events(ctx, p, request.Conversation, published["snapshot_seq"].(int64))
	if status, code, _ := fault.Public(err); status != 410 || code != "snapshot_required" {
		t.Fatalf("derived history kept a stale cursor: %v", err)
	}
	snap, err := s.Snapshot(ctx, p, request.Conversation, "", "")
	check(t, err)
	if len(snap["messages"].([]Message)) != 0 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps WHERE result IS NOT NULL`) != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE body IS NOT NULL`) != 0 {
		t.Fatal("derived history retained after clear")
	}
	if _, err = s.Post(ctx, p, request.Conversation, PostMessage{ClientID: id(), Content: "more"}); !errors.Is(err, fault.Conflict) {
		t.Fatalf("revived cleared sources: %v", err)
	}
}

func TestConversationDigestClearDuringModelRequest(t *testing.T) {
	ctx, s, p, _ := fixture(t)
	source := digestSource(t, ctx, s, p, "selected")
	request := CreateDigest{Conversation: id(), ClientID: id(), Sources: []string{source}, Content: "summarize"}
	_, err := s.CreateDigest(ctx, p, request)
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil || lease.Profile != digestProfile {
		t.Fatal("missing digest lease")
	}
	transport := s.model.http.Transport
	s.model.http.Transport = responseFixture(func(req *http.Request) (*http.Response, error) {
		// While the model is in flight, a normal message can take the interactive
		// slot and a source clear can acquire the account lock.
		msg, err := s.Post(ctx, p, source, PostMessage{ClientID: id(), Content: "another question"})
		check(t, err)
		chat, err := s.runtime.Claim(ctx, "agent-interactive")
		check(t, err)
		if chat == nil || chat.RunID != msg.RunID {
			t.Fatal("digest blocked foreground chat")
		}
		snap, err := s.Snapshot(ctx, p, source, "", "")
		check(t, err)
		_, err = s.ClearHistory(ctx, p, source, DeleteHistory{Key: id(), Through: snap["snapshot_seq"].(int64), Version: snap["context_version"].(int64)})
		check(t, err)
		return transport.RoundTrip(req)
	})
	if _, err = s.Digest(ctx, *lease); !errors.Is(err, agent.ErrStale) {
		t.Fatalf("late model response survived history clear: %v", err)
	}
	snap, err := s.Snapshot(ctx, p, request.Conversation, "", "")
	check(t, err)
	publish, err := s.runtime.Claim(ctx, "control")
	check(t, err)
	if publish != nil || len(snap["messages"].([]Message)) != 0 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps WHERE result IS NOT NULL`) != 0 {
		t.Fatal("cleared digest was cached or scheduled for publication")
	}
}

func TestConversationDigestRetryCancelAndLogout(t *testing.T) {
	ctx, s, _, _ := fixture(t)
	subject := id() + "@example.invalid"
	signIn := func() Session {
		login, err := testutil.SignIn(ctx, s.pool, subject)
		check(t, err)
		session, err := s.auth.Authenticate(ctx, login["access_token"].(string))
		check(t, err)
		return session
	}
	p, other := signIn(), signIn()
	source := digestSource(t, ctx, s, p, "calendar request")
	request := CreateDigest{Conversation: id(), ClientID: id(), Sources: []string{source}, Content: "TEST_CALENDAR"}
	accepted, err := s.CreateDigest(ctx, p, request)
	check(t, err)
	l, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if l == nil {
		t.Fatal("missing digest")
	}
	_, err = s.Digest(ctx, *l)
	if err == nil || errors.Is(err, agent.ErrSuspended) {
		t.Fatal("tool output was accepted")
	}
	check(t, s.runtime.Finish(ctx, *l, nil, err))
	retry, err := s.RetryReply(ctx, p, request.Conversation, accepted["run_id"].(string))
	check(t, err)
	l, err = s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if l == nil || l.RunID != retry.RunID || l.Profile != digestProfile || acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations`) != 0 {
		t.Fatal("retried as an executable task")
	}
	run, err := s.runtime.Get(ctx, p, retry.RunID)
	check(t, err)
	check(t, s.CancelRun(ctx, p, retry.RunID, run.Version))
	if err = s.runtime.CheckLease(ctx, *l); !errors.Is(err, agent.ErrStale) {
		t.Fatalf("canceled run still live: %v", err)
	}
	pending, err := s.Post(ctx, p, request.Conversation, PostMessage{ClientID: id(), Content: "summary only"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Digest)
	request.Conversation = id()
	current, err := s.CreateDigest(ctx, p, request)
	check(t, err)
	request.Conversation = id()
	independent, err := s.CreateDigest(ctx, other, request)
	check(t, err)
	check(t, s.auth.Logout(ctx, p))
	survivor, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if p.UserID != other.UserID || survivor == nil || survivor.RunID != independent["run_id"] {
		t.Fatal("logout canceled another session's digest")
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM run_slots WHERE run_id=$1`, current["run_id"]) != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM prepared_outputs WHERE run_id=$1 AND body IS NULL AND state='suppressed'`, pending.RunID) != 1 {
		t.Fatal("logout left a queued digest or pending publication")
	}
}
