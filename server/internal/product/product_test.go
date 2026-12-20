package product

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"personal-agent/server/internal/testutil"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
)

type responseFixture func(*http.Request) (*http.Response, error)

func (f responseFixture) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (context.Context, *Service, Session, Session) {
	t.Helper()
	database := os.Getenv("TEST_DATABASE_URL")
	if database == "" {
		t.Skip("requires the disposable PostgreSQL fixture")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	t.Cleanup(cancel)
	pool, err := pgxpool.New(ctx, database)
	check(t, err)
	t.Cleanup(pool.Close)
	_, err = pool.Exec(ctx, `TRUNCATE users,checkpoints CASCADE`)
	check(t, err)
	a := auth.New(pool)
	email := id() + "@example.invalid"
	_, err = testutil.CreateAccount(ctx, a.Pool, email)
	check(t, err)
	login, err := testutil.SignIn(ctx, a.Pool, email)
	check(t, err)
	user, err := a.Authenticate(ctx, login["access_token"].(string))
	check(t, err)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	challenge, err := a.Challenge(ctx, user, id(), base64.StdEncoding.EncodeToString(pub), "")
	check(t, err)
	bound, err := a.Register(ctx, user, challenge.ID, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(challenge.SigningPayload()))), "")
	check(t, err)
	device, err := a.Authenticate(ctx, bound["device_token"].(string))
	check(t, err)
	key := []byte("01234567890123456789012345678901")
	service := New(pool, a, agent.New(pool, a, key), key)
	service.push = nil
	service.model = &provider{name: "fixture", key: "synthetic", maxCost: 10000, pricing: agent.Pricing{InputRate: 1000, OutputRate: 2000, MaxOutput: 768},
		http: &http.Client{Transport: responseFixture(func(req *http.Request) (*http.Response, error) {
			var in struct {
				Messages []struct {
					Content string `json:"content"`
					Role    string `json:"role"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(req.Body).Decode(&in); err != nil {
				return nil, err
			}
			content := "确定性回复"
			if strings.Contains(in.Messages[0].Content, "single short") {
				content = "回顾已完成的提醒。"
			}
			if strings.Contains(in.Messages[0].Content, "review profile") {
				content = "DEFER"
				if strings.Contains(in.Messages[0].Content, "final review") {
					content = "SEND"
				}
			}
			choice := Object{"message": Object{"content": content}, "finish_reason": "stop"}
			if len(in.Messages) > 1 && in.Messages[len(in.Messages)-1].Role == "user" && strings.Contains(in.Messages[len(in.Messages)-1].Content, "TEST_CALENDAR") {
				arguments := `{"mode":"new","title":"synthetic appointment"}`
				if strings.Contains(in.Messages[len(in.Messages)-1].Content, "TEST_CALENDAR_RFC") {
					arguments = `{"mode":"new","title":"测试日程","start_local":"2027-01-02T23:00:00+08:00","end_local":"2027-01-03T00:00:00+08:00"}`
				}
				if strings.Contains(in.Messages[len(in.Messages)-1].Content, "TEST_CALENDAR_CONTINUE") {
					arguments = `{"mode":"continue","time_zone":"Asia/Shanghai"}`
				}
				choice = Object{"message": Object{"tool_calls": []Object{{"id": "call_calendar", "type": "function",
					"function": Object{"name": "calendar_create", "arguments": arguments}}}},
					"finish_reason": "tool_calls"}
			}
			if len(in.Messages) > 1 && in.Messages[len(in.Messages)-1].Role == "user" && strings.Contains(in.Messages[len(in.Messages)-1].Content, "TEST_REMINDER") {
				spec := Object{"instruction": "合成提醒", "time_zone": "UTC", "expires_at_ms": time.Now().Add(48 * time.Hour).UnixMilli()}
				switch in.Messages[len(in.Messages)-1].Content {
				case "TEST_REMINDER_WEEKLY":
					spec["recurrence"], spec["first_fire_at_ms"] = "weekly", time.Now().Add(time.Hour).UnixMilli()
					spec["week_days"] = []int{1, 2, 3, 4, 5, 6, 7}
				case "TEST_REMINDER_LEAVE":
					spec["leave_place"] = "work"
				default:
					spec["instruction"], spec["daily_steps"], spec["expires_at_ms"] = "合成步数提醒", 5000, time.Now().Add(time.Hour).UnixMilli()
				}
				args, _ := json.Marshal(spec)
				choice = Object{"message": Object{"tool_calls": []Object{{"id": "call_reminder", "type": "function",
					"function": Object{"name": "condition_reminder", "arguments": string(args)}}}}, "finish_reason": "tool_calls"}
			}
			raw, _ := json.Marshal(Object{"choices": []Object{choice}, "usage": Object{"prompt_tokens": 30, "completion_tokens": 12}})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
		})}}
	return ctx, service, user, device
}

func work(t *testing.T, ctx context.Context, s *Service, queue string, handler jobs.Handler) {
	t.Helper()
	lease, err := s.runtime.Claim(ctx, queue)
	check(t, err)
	deadline := time.Now().Add(2 * time.Second)
	for lease == nil && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
		lease, err = s.runtime.Claim(ctx, queue)
		check(t, err)
	}
	if lease == nil {
		t.Fatal("expected work item for " + queue)
	}
	result, err := handler(ctx, *lease)
	if errors.Is(err, agent.ErrSuspended) {
		return
	}
	check(t, err)
	check(t, s.runtime.Finish(ctx, *lease, result, nil))
}

func TestMVPChatReplayAndDeletion(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	s.model.draftEnabled = true
	s.model.http = &http.Client{Transport: responseFixture(func(r *http.Request) (*http.Response, error) {
		var request struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.Stream {
			return nil, errors.New("expected a streaming request")
		}
		data := strings.Join([]string{
			`data: {"choices":[{"index":0,"delta":{"content":"确定性"}}]}`,
			`data: {"choices":[{"index":0,"delta":{"content":"回复"}}]}`,
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":22,"completion_tokens":5}}`,
			`data: [DONE]`,
		}, "\n\n") + "\n"
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
	})}
	post := PostMessage{ClientID: id(), Content: "synthetic chat"}
	upper := strings.ToUpper(conversation.ID)
	accepted, err := s.Post(ctx, user, upper, post)
	check(t, err)
	repeat, err := s.Post(ctx, user, conversation.ID, post)
	check(t, err)
	if accepted != repeat {
		t.Fatalf("repeat changed IDs: %#v", repeat)
	}
	post.Content = "different"
	if _, err = s.Post(ctx, user, conversation.ID, post); !errors.Is(err, fault.Conflict) {
		t.Fatalf("changed body: %v", err)
	}
	work(t, ctx, s, "agent-shared", s.Main)
	var fragments int
	check(t, s.pool.QueryRow(ctx, `SELECT count(*) FROM draft_fragments WHERE run_id=$1`, accepted.RunID).Scan(&fragments))
	if fragments != 2 {
		t.Fatalf("draft stream did not record two fragments: %d", fragments)
	}
	provisional, err := s.Snapshot(ctx, user, upper, "", "")
	check(t, err)
	if len(provisional["draft_snapshots"].([]Object)) != 1 {
		t.Fatal("prepared draft missing")
	}
	_, err = s.Events(ctx, user, upper, 0)
	check(t, err)
	work(t, ctx, s, "control", s.Publish)
	snapshot, err := s.Snapshot(ctx, user, conversation.ID, "", "")
	check(t, err)
	messages := snapshot["messages"].([]Message)
	if len(messages) != 2 || messages[1].Text != "确定性回复" || len(snapshot["draft_snapshots"].([]Object)) != 0 {
		t.Fatalf("unexpected snapshot: %#v", snapshot)
	}
	events, err := s.Events(ctx, user, conversation.ID, 0)
	check(t, err)
	if len(events) < 4 {
		t.Fatalf("missing replay: %#v", events)
	}
	receipt := MessageReceipt{Message: messages[1].ID, Version: 1, Stage: "displayed", Observed: time.Now().UnixMilli()}
	out, err := s.MessageReceipts(ctx, device, []MessageReceipt{receipt, receipt})
	check(t, err)
	if out[1]["status"] != "duplicate" {
		t.Fatalf("receipt replay: %#v", out)
	}
	_, err = s.ClearHistory(ctx, user, conversation.ID, DeleteHistory{Version: snapshot["context_version"].(int64), Through: snapshot["snapshot_seq"].(int64), Key: id()})
	check(t, err)
	if _, err = s.Message(ctx, user, conversation.ID, messages[1].ID); !errors.Is(err, fault.NotFound) {
		t.Fatalf("deleted message: %v", err)
	}
	_, err = s.Events(ctx, user, conversation.ID, 0)
	if status, _, _ := fault.Public(err); status != 410 {
		t.Fatalf("obsolete replay: %v", err)
	}
}

func TestMVPCalendarPermissionAndDelivery(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "TEST_CALENDAR_RFC 请创建日程「测试日程」，从 2027-01-02T23:00:00+08:00 到 2027-01-03T00:00:00+08:00。"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	approvals, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	items := approvals["items"].([]Approval)
	if len(items) != 1 || items[0].Device != device.DeviceID {
		t.Fatalf("invalid approval %#v", items)
	}
	var args CalendarArguments
	check(t, json.Unmarshal(items[0].Arguments, &args))
	wantStart := time.Date(2027, 1, 2, 15, 0, 0, 0, time.UTC).UnixMilli()
	wantEnd := time.Date(2027, 1, 2, 16, 0, 0, 0, time.UTC).UnixMilli()
	if args.Start != wantStart || args.End != wantEnd {
		t.Fatalf("expected midnight end on the next local day, got %#v", args)
	}
	before, err := s.Commands(ctx, device)
	check(t, err)
	if len(before["items"].([]Command)) != 0 {
		t.Fatal("command before approval")
	}
	_, err = s.Decide(ctx, user, items[0].ID, Decision{Version: 1, Choice: "allow", Key: id()})
	check(t, err)
	ready, err := s.Commands(ctx, device)
	check(t, err)
	cmds := ready["items"].([]Command)
	if len(cmds) != 1 {
		t.Fatalf("pending command: %#v", cmds)
	}
	cmd := cmds[0]
	in := CommandStart{Operation: cmd.Operation, Digest: cmd.Digest}
	first, err := s.StartCommand(ctx, device, cmd.ID, in)
	check(t, err)
	second, err := s.StartCommand(ctx, device, cmd.ID, in)
	check(t, err)
	if first["granted"] != true || second["granted"] != false {
		t.Fatalf("permit replay: %#v / %#v", first, second)
	}
	result := CommandResult{Operation: cmd.Operation, Digest: cmd.Digest, State: "succeeded", Result: Object{"status": "synthetic-write"}, Key: id()}
	_, err = s.Result(ctx, device, cmd.ID, result)
	check(t, err)
	_, err = s.Result(ctx, device, cmd.ID, result)
	check(t, err)
	tasks, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	if task := tasks["items"].([]Task)[0]; task.Lifecycle != "completed" {
		t.Fatalf("operation result did not complete task: %#v", task)
	}
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	saved, err := s.Snapshot(ctx, user, conversation.ID, "", "")
	check(t, err)
	if len(saved["messages"].([]Message)) != 2 {
		t.Fatalf("missing result: %#v", saved)
	}
}

func TestMVPCalendarCancelWithdrawsApproval(t *testing.T) {
	for _, runtimeCancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("runtimeCancel=%t", runtimeCancel), func(t *testing.T) {
			ctx, s, user, device := fixture(t)
			conversation, err := s.CreateConversation(ctx, user, id())
			check(t, err)
			input := PostMessage{ClientID: id(), Content: "TEST_CALENDAR 「synthetic appointment」 2027-01-02 20:00–20:05 UTC"}
			result, err := s.Post(ctx, user, conversation.ID, input)
			check(t, err)
			work(t, ctx, s, "agent-shared", s.Main)
			before, err := s.Approvals(ctx, user, "pending", "")
			check(t, err)
			items := before["items"].([]Approval)
			if len(items) != 1 {
				t.Fatalf("expected one pending approval, got %#v", items)
			}

			run, err := s.runtime.Get(ctx, user, result.RunID)
			check(t, err)
			if runtimeCancel {
				check(t, s.runtime.Cancel(ctx, user, run.ID, run.Version))
			} else {
				check(t, s.CancelRun(ctx, user, run.ID, run.Version))
				check(t, s.CancelRun(ctx, user, run.ID, run.Version))
			}
			after, err := s.Approvals(ctx, user, "pending", "")
			check(t, err)
			history, err := s.Approvals(ctx, user, "", "")
			check(t, err)
			historyItems := history["items"].([]Approval)
			if len(after["items"].([]Approval)) != 0 || len(historyItems) != 1 || historyItems[0].State != "canceled" {
				t.Fatalf("wrong pending or historical state: %#v / %#v", after, history)
			}
			if !runtimeCancel {
				var approval, op string
				check(t, s.pool.QueryRow(ctx, `SELECT a.state,o.state FROM approvals a
					JOIN tool_operations o ON o.id=a.operation_id WHERE a.id=$1`, items[0].ID).Scan(&approval, &op))
				if approval != "canceled" || op != "canceled" || historyItems[0].Version != items[0].Version+1 {
					t.Fatalf("cancel was not persisted exactly once: %s/%s, version %d", approval, op, historyItems[0].Version)
				}
			}
			_, err = s.Decide(ctx, user, items[0].ID, Decision{Version: items[0].Version, Choice: "allow", Key: id()})
			if !errors.Is(err, fault.Conflict) {
				t.Fatalf("stale approval did not reject: %v", err)
			}
			commands, err := s.Commands(ctx, device)
			check(t, err)
			if len(commands["items"].([]Command)) != 0 {
				t.Fatal("canceled approval issued a device command")
			}
		})
	}
}

func TestMVPListenerEventAndProactive(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	var rule Rule
	check(t, json.Unmarshal([]byte(`{"op":"all","window":{"kind":"local_day","time_zone":"UTC"},"conditions":[{"id":"steps","kind":"health.daily_steps","operator":"gte","value":5000}],"emit":{"kind":"once_per_window","on_new_subscription":"recheck"}}`), &rule))
	task, err := s.CreateTask(ctx, user, CreateTask{Kind: "event", Goal: "notify", Instruction: "合成条件提醒", Conversation: conversation.ID,
		Device: device.DeviceID, Expires: time.Now().Add(time.Hour).UnixMilli(), Rule: &rule, Key: id()})
	check(t, err)
	config, err := s.Listeners(ctx, device, 0)
	check(t, err)
	raw, _ := json.Marshal(config)
	var installed struct {
		Revision int64       `json:"revision"`
		Upserts  []WatchSpec `json:"upserts"`
	}
	check(t, json.Unmarshal(raw, &installed))
	if len(installed.Upserts) != 1 {
		t.Fatalf("missing listener: %#v", config)
	}
	now := time.Now().UTC()
	in := DeviceEvent{ID: id(), Watch: installed.Upserts[0].ID, Revision: installed.Revision, At: now.UnixMilli(), Window: now.Format("2006-01-02"), Data: Object{"matched": true}}
	batch, err := s.Ingest(ctx, device, []DeviceEvent{in, in})
	check(t, err)
	results := batch
	if results[0]["status"] != "accepted" || results[1]["status"] != "duplicate" ||
		results[0]["matched_subscriptions"] != int64(1) || results[1]["matched_subscriptions"] != int64(1) {
		t.Fatalf("event receipt: %#v", batch)
	}
	if l, err := s.runtime.Claim(ctx, "control"); err != nil || l != nil {
		t.Fatalf("dispatched before receipt: %v %v", l, err)
	}
	_, err = s.Receipt(ctx, device, ListenerReceipt{Seq: 1, Revision: installed.Revision, Results: []WatchResult{{ID: in.Watch, State: "running"}}})
	check(t, err)
	work(t, ctx, s, "control", s.Dispatch)
	work(t, ctx, s, "agent-shared", s.EventRun)
	before, err := s.Task(ctx, user, task["task_id"].(string))
	check(t, err)
	if before.Lifecycle != "open" {
		t.Fatalf("task completed before message: %#v", before)
	}
	work(t, ctx, s, "control", s.Publish)
	after, err := s.Task(ctx, user, before.ID)
	check(t, err)
	if after.Lifecycle != "completed" {
		t.Fatalf("task did not complete: %#v", after)
	}
	if after.Detail.DeviceTrigger == nil || after.Detail.DeviceTrigger.EventID != in.ID || after.Detail.DeviceTrigger.State != "published" || after.Detail.ResultMessage == nil {
		t.Fatalf("expected published trigger correlated to the source event: %#v", after.Detail)
	}
	_, err = s.MessageReceipts(ctx, device, []MessageReceipt{{Message: *after.Detail.ResultMessage, Version: 1, Stage: "displayed", Observed: time.Now().UnixMilli()}})
	check(t, err)
	seen, err := s.Task(ctx, user, before.ID)
	check(t, err)
	if seen.Detail.DeviceTrigger == nil || seen.Detail.DeviceTrigger.State != "displayed" ||
		seen.Detail.DeviceTrigger.DispatchID != after.Detail.DeviceTrigger.DispatchID {
		t.Fatalf("device receipt did not advance the existing dispatch: %#v", seen.Detail)
	}
	updated, err := s.Listeners(ctx, device, installed.Revision)
	check(t, err)
	if updated["mode"] != "delta" || len(updated["removed_watch_keys"].([]string)) != 1 {
		t.Fatalf("listener was not retired: %#v", updated)
	}
	topic, err := s.SetTopic(ctx, user, topicKey, TopicSettings{Enabled: true, Scopes: []string{"tasks.completed"}, Zone: "UTC", Cooldown: 7200})
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second' WHERE task_id=$1`, topic.ID)
	check(t, err)
	check(t, s.maintain(ctx))
	work(t, ctx, s, "agent-shared", s.Proactive)
	var deferred, parentRun string
	check(t, s.pool.QueryRow(ctx, `SELECT id::text,run_id::text FROM candidates WHERE task_id=$1 AND state='deferred'`, topic.ID).Scan(&deferred, &parentRun))
	_, err = s.pool.Exec(ctx, `UPDATE jobs SET available_at=now()-interval '1 second' WHERE run_id=$1 AND state='queued'`, parentRun)
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Proactive)
	work(t, ctx, s, "control", s.Publish)
	var message, candidate string
	check(t, s.pool.QueryRow(ctx, `SELECT message_id::text,id::text FROM candidates WHERE task_id=$1 AND state='published'`, topic.ID).Scan(&message, &candidate))
	if deferred != candidate {
		t.Fatal("deferred review changed the candidate")
	}
	var reviews int
	check(t, s.pool.QueryRow(ctx, `SELECT count(*) FROM review_decisions WHERE candidate_id=$1`, candidate).Scan(&reviews))
	if reviews != 2 {
		t.Fatalf("expected two reviews, got %d", reviews)
	}
	_, err = s.TopicFeedback(ctx, user, topicKey, Feedback{Message: message, Candidate: candidate, Kind: "stop_topic", Key: id()})
	check(t, err)
	stopped, err := loadTopic(ctx, s.pool, user.UserID)
	check(t, err)
	if stopped.Enabled {
		t.Fatal("topic remained active")
	}
}

func TestMVPMainReminderRequiresApproval(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "TEST_REMINDER"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	tasks, err := s.Tasks(ctx, user, "", "")
	check(t, err)
	if len(tasks["items"].([]Task)) != 0 {
		t.Fatal("a model proposal created a task before user approval")
	}
	approvals, err := s.Approvals(ctx, user, "pending", "")
	check(t, err)
	first := approvals["items"].([]Approval)[0]
	if first.Action != "task.create" || first.Device != device.DeviceID {
		t.Fatalf("unexpected proposal: %#v", first)
	}
	in := Decision{Version: 1, Choice: "allow", Key: id()}
	_, err = s.Decide(ctx, user, first.ID, in)
	check(t, err)
	_, err = s.Decide(ctx, user, first.ID, in)
	check(t, err)
	tasks, err = s.Tasks(ctx, user, "", "")
	check(t, err)
	if len(tasks["items"].([]Task)) != 1 {
		t.Fatal("approved reminder was lost or duplicated")
	}
	commands, err := s.Commands(ctx, device)
	check(t, err)
	if len(commands["items"].([]Command)) != 0 {
		t.Fatal("reminder approval created a device write command")
	}
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
}

func TestMVPAccountEraseFencesDelivery(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	acceptanceReminder(t, ctx, s, user, device, conv.ID, acceptanceStepRule)
	_, err = s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "synthetic private input"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	_, err = s.SaveNotificationToken(ctx, device, NotificationToken{Token: strings.Repeat("a", 64), Environment: "sandbox", AppVersion: "fixture"})
	check(t, err)
	check(t, s.auth.DeleteAccount(ctx, user))
	check(t, s.Erase(ctx, user.UserID))
	check(t, s.auth.Erase(ctx, user.UserID))
	var active, bodies, tokens int
	check(t, s.pool.QueryRow(ctx, `SELECT
  (SELECT count(*) FROM users WHERE id=$1 AND active),
  (SELECT count(*) FROM messages WHERE user_id=$1 AND body IS NOT NULL)
    + (SELECT count(*) FROM prepared_outputs WHERE user_id=$1 AND body IS NOT NULL),
  (SELECT count(*) FROM notification_tokens WHERE user_id=$1)`, user.UserID).Scan(&active, &bodies, &tokens))
	if active+bodies+tokens != 0 {
		t.Fatalf("erasure left active=%d bodies=%d tokens=%d", active, bodies, tokens)
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM watches WHERE user_id=$1`, user.UserID) != 0 ||
		acceptanceCount(t, ctx, s, `SELECT count(*) FROM subscriptions WHERE user_id=$1`, user.UserID) != 0 {
		t.Fatal("erasure retained reminder conditions or subscriptions")
	}
	if _, err = s.SaveNotificationToken(ctx, device, NotificationToken{Token: strings.Repeat("a", 64), Environment: "sandbox", AppVersion: "fixture"}); !errors.Is(err, fault.Unauthorized) {
		t.Fatalf("old device survived deletion: %v", err)
	}
}

func TestMVPNotificationRetryKeepsMessage(t *testing.T) {
	ctx, s, user, device := fixture(t)
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	requests := 0
	mock := responseFixture(func(r *http.Request) (*http.Response, error) {
		requests++
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		if r.URL.Host != "api.sandbox.push.apple.com" || r.Header.Get("apns-collapse-id") == "" || strings.Contains(string(raw), "确定性回复") {
			return nil, errors.New("invalid private notification envelope")
		}
		status := 200
		if requests == 1 {
			status = 503
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	s.push = &pushClient{key: privateKey, keyID: "test", team: "test", topic: "app.personalagent.ios", client: &http.Client{Transport: mock}}
	_, err = s.SaveNotificationToken(ctx, device, NotificationToken{Token: strings.Repeat("a", 64), Environment: "sandbox", AppVersion: "fixture"})
	check(t, err)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	_, err = s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "synthetic notification"})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)
	lease, err := s.runtime.Claim(ctx, "control")
	check(t, err)
	if lease == nil || lease.Kind != "notify" {
		t.Fatalf("notification work missing: %#v", lease)
	}
	if _, err = s.Notify(ctx, *lease); err == nil {
		t.Fatal("unavailable provider should retry")
	}
	check(t, s.runtime.Retry(ctx, *lease, 0))
	work(t, ctx, s, "control", s.Notify)
	var accepted, modelSteps int
	check(t, s.pool.QueryRow(ctx, `SELECT count(*) FROM notifications WHERE user_id=$1 AND state='accepted'`, user.UserID).Scan(&accepted))
	check(t, s.pool.QueryRow(ctx, `SELECT count(*) FROM model_steps WHERE user_id=$1`, user.UserID).Scan(&modelSteps))
	if accepted != 1 || modelSteps != 1 || requests != 2 {
		t.Fatalf("accepted=%d steps=%d transport_calls=%d", accepted, modelSteps, requests)
	}
	snapshot, err := s.Snapshot(ctx, user, conv.ID, "", "")
	check(t, err)
	if len(snapshot["messages"].([]Message)) != 2 {
		t.Fatal("notification retry changed the conversation")
	}
}
