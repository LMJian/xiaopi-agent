package product

import (
	"context"
	"encoding/json"
	"fmt"
	"personal-agent/server/internal/testutil"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/fault"
)

func TestUIReadModels(t *testing.T) {
	ctx, s, user, device := fixture(t)
	longInput := strings.Repeat("🙂", 240)
	var firstConversation string
	for i := 0; i < 35; i++ {
		conversation, err := s.CreateConversation(ctx, user, id())
		check(t, err)
		_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: longInput})
		check(t, err)
		firstConversation = conversation.ID
	}
	failedContext, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Conversations(failedContext, user, ""); err == nil {
		t.Fatal("database cancellation became a successful empty conversation page")
	}
	page, err := s.Conversations(ctx, user, "")
	check(t, err)
	summaries := page["items"].([]Conversation)
	if len(summaries) != 32 {
		t.Fatalf("summary page has %d items", len(summaries))
	}
	metadataBytes := 0
	seen := map[string]bool{}
	for _, summary := range summaries {
		if utf8.RuneCountInString(summary.Title) != 80 || utf8.RuneCountInString(summary.Preview) != 160 || summary.Updated <= 0 {
			t.Fatalf("summary limits missing: %#v", summary)
		}
		seen[summary.ID] = true
		metadataBytes += len(summary.Title) + len(summary.Preview)
	}
	second, err := s.Conversations(ctx, user, page["next_cursor"].(string))
	check(t, err)
	if len(second["items"].([]Conversation)) != 3 || second["next_cursor"] != nil {
		t.Fatal("summary cursor did not progress")
	}
	for _, summary := range second["items"].([]Conversation) {
		if seen[summary.ID] {
			t.Fatal("summary repeated across pages")
		}
	}
	if metadataBytes != 30720 {
		t.Fatalf("unexpected UTF8 metadata workload: %d", metadataBytes)
	}

	var rule Rule
	check(t, json.Unmarshal([]byte(`{"op":"all","window":{"kind":"local_day","time_zone":"Asia/Shanghai"},"conditions":[{"id":"steps","kind":"health.daily_steps","operator":"gte","value":8000},{"id":"home","kind":"location.entered","place_ref":"home"}],"emit":{"kind":"once_per_window","on_new_subscription":"recheck"}}`), &rule))
	created, err := s.CreateTask(ctx, user, CreateTask{Kind: "event", Goal: "notify", Instruction: "合成拉伸提醒", Conversation: firstConversation,
		Device: device.DeviceID, Expires: time.Now().Add(time.Hour).UnixMilli(), Rule: &rule, Key: id()})
	check(t, err)
	assertCurrentTask := func(value Object) Task {
		t.Helper()
		data, err := json.Marshal(value)
		check(t, err)
		var task Task
		check(t, json.Unmarshal(data, &task))
		if task.Detail == nil || task.TimelineSeq < 1 || task.Conversation != firstConversation || task.Created <= 0 {
			t.Fatal("Task mutation omitted its required current projection")
		}
		return task
	}
	assertUnchangedIntent := func(current Task, command string) {
		t.Helper()
		request := UpdateTask{Version: current.Version, Command: command, Key: id()}
		for attempt := 0; attempt < 2; attempt++ {
			value, err := s.TaskIntent(ctx, user, current.ID, request)
			check(t, err)
			unchanged := assertCurrentTask(value)
			if unchanged.ID != current.ID || unchanged.Version != current.Version || unchanged.TimelineSeq != current.TimelineSeq || unchanged.Intent != current.Intent {
				t.Fatal("unchanged intent or its replay changed task identity, version, timeline or state")
			}
		}
	}
	current := assertCurrentTask(created)
	paused, err := s.TaskIntent(ctx, user, current.ID, UpdateTask{Version: current.Version, Command: "pause", Key: id()})
	check(t, err)
	current = assertCurrentTask(paused)
	if current.Detail.Stage != "paused" {
		t.Fatal("Task mutation returned a stale detail projection")
	}
	assertUnchangedIntent(current, "pause")
	resumed, err := s.TaskIntent(ctx, user, current.ID, UpdateTask{Version: current.Version, Command: "resume", Key: id()})
	check(t, err)
	assertUnchangedIntent(assertCurrentTask(resumed), "resume")
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM product_commands WHERE user_id=$1 AND (response ? 'instruction' OR response ? 'rule')`, user.UserID) != 0 {
		t.Fatal("Task mutation receipt duplicated task content")
	}
	task, err := s.Task(ctx, user, created["task_id"].(string))
	check(t, err)
	if task.Conversation != firstConversation || task.Created <= 0 || task.Instruction != "合成拉伸提醒" || task.Rule == nil || len(task.Rule.Conditions) != 2 {
		t.Fatalf("task detail mapping missing: %#v", task)
	}
	run, err := s.runtime.Create(ctx, user, agent.Spec{Aggregate: "task:" + task.ID, Profile: eventProfile, OriginDevice: device.DeviceID,
		Deadline: time.Now().Add(time.Hour), MaxSteps: 1, MaxCost: 1})
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE runs SET state='failed',reason='synthetic_read_test' WHERE id=$1`, run)
	check(t, err)
	occurrence := id()
	_, err = s.pool.Exec(ctx, `INSERT INTO task_occurrences(id,user_id,task_id,trigger_key,trigger_version,window_key,state,run_id,deadline)
        VALUES($1,$2,$3,'synthetic',1,'synthetic','failed',$4,now()+interval '1 hour')`, occurrence, user.UserID, task.ID, run)
	check(t, err)
	detail, err := s.Task(ctx, user, task.ID)
	check(t, err)
	if detail.LatestRun == nil || *detail.LatestRun != run || detail.OccurrenceState == nil || *detail.OccurrenceState != "failed" ||
		detail.OccurrenceDeadline == nil || *detail.OccurrenceDeadline <= time.Now().UnixMilli() {
		t.Fatal("latest occurrence fields do not match persisted execution")
	}

	otherEmail := id() + "@example.invalid"
	_, err = testutil.CreateAccount(ctx, s.auth.Pool, otherEmail)
	check(t, err)
	otherLogin, err := testutil.SignIn(ctx, s.auth.Pool, otherEmail)
	check(t, err)
	other, err := s.auth.Authenticate(ctx, otherLogin["access_token"].(string))
	check(t, err)
	_, err = s.Task(ctx, other, task.ID)
	if err != fault.NotFound {
		t.Fatalf("cross-account task returned %v", err)
	}
	empty, err := s.Conversations(ctx, other, "")
	check(t, err)
	if len(empty["items"].([]Conversation)) != 0 {
		t.Fatal("cross-account summaries leaked")
	}

	target := summaries[0]
	_, err = s.ClearHistory(ctx, user, target.ID, DeleteHistory{Version: target.Context, Through: target.Seq, Key: id()})
	check(t, err)
	cleared, err := s.Conversations(ctx, user, "")
	check(t, err)
	for _, summary := range cleared["items"].([]Conversation) {
		if summary.ID == target.ID && (summary.Title != "新对话" || summary.Preview != "") {
			t.Fatal("cleared history remained in summary")
		}
	}
	t.Logf("UI_READ_METRICS %s", fmt.Sprintf(`{"max_page_rows":%d,"max_metadata_bytes":%d}`, len(summaries), metadataBytes))
}

func TestUISuggestionReadIsolationAndPagination(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	topic, err := s.SetTopic(ctx, user, topicKey, TopicSettings{Enabled: true, Scopes: []string{"tasks.completed"}, Zone: "UTC", Cooldown: 7200})
	check(t, err)
	var conversation string
	check(t, s.pool.QueryRow(ctx, `SELECT conversation_id::text FROM tasks WHERE id=$1`, topic.ID).Scan(&conversation))
	for i := 0; i < 36; i++ {
		run, err := s.runtime.Create(ctx, user, agent.Spec{Aggregate: "read-fixture:" + id(), Profile: proactiveProfile, Deadline: time.Now().Add(time.Hour), MaxSteps: 1, MaxCost: 1})
		check(t, err)
		message := id()
		encrypted, err := s.seal(user.UserID, conversation, "message:"+message, []byte(fmt.Sprintf("合成建议 %d", i)))
		check(t, err)
		state := "published"
		if i == 34 {
			state = "suppressed"
		}
		if i == 35 {
			encrypted = nil
		}
		_, err = s.pool.Exec(ctx, `UPDATE conversations SET event_seq=event_seq+1,context_version=context_version+1 WHERE id=$1`, conversation)
		check(t, err)
		_, err = s.pool.Exec(ctx, `INSERT INTO messages(id,user_id,conversation_id,role,source_run_id,seq,body,created_at)
            SELECT $1,$2,$3,'assistant',$4,event_seq,$5,now()-make_interval(secs=>$6) FROM conversations WHERE id=$3`, message, user.UserID, conversation, run, encrypted, i)
		check(t, err)
		_, err = s.pool.Exec(ctx, `INSERT INTO candidates(id,user_id,run_id,task_id,task_version,context_version,memory_epoch,state,deadline,message_id,evidence_digest)
            SELECT $1,$2,$3,$4,1,0,memory_epoch,$5,now()+interval '1 hour',$6,decode(repeat('00',32),'hex') FROM user_control WHERE user_id=$2`, id(), user.UserID, run, topic.ID, state, message)
		check(t, err)
	}
	failedContext, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := s.Suggestions(failedContext, user, ""); err == nil {
		t.Fatal("database cancellation became a successful empty suggestion page")
	}
	first, err := s.Suggestions(ctx, user, "")
	check(t, err)
	items := first["items"].([]Message)
	if len(items) != 32 {
		t.Fatalf("suggestion first page: %d", len(items))
	}
	seen := map[string]bool{}
	for _, m := range items {
		if m.Candidate == nil || m.Conversation != conversation {
			t.Fatal("missing candidate source")
		}
		seen[m.ID] = true
	}
	second, err := s.Suggestions(ctx, user, first["next_cursor"].(string))
	check(t, err)
	if len(second["items"].([]Message)) != 2 || second["next_cursor"] != nil {
		t.Fatal("suggestion cursor or visibility filtering failed")
	}
	for _, m := range second["items"].([]Message) {
		if seen[m.ID] {
			t.Fatal("suggestion repeated")
		}
	}
	otherEmail := id() + "@example.invalid"
	_, err = testutil.CreateAccount(ctx, s.auth.Pool, otherEmail)
	check(t, err)
	login, err := testutil.SignIn(ctx, s.auth.Pool, otherEmail)
	check(t, err)
	other, err := s.auth.Authenticate(ctx, login["access_token"].(string))
	check(t, err)
	empty, err := s.Suggestions(ctx, other, "")
	check(t, err)
	if len(empty["items"].([]Message)) != 0 {
		t.Fatal("cross-account suggestions leaked")
	}
	_, err = s.Suggestions(ctx, other, items[0].ID)
	if err != fault.NotFound {
		t.Fatalf("foreign cursor returned %v", err)
	}
	_, err = s.Suggestions(ctx, user, "invalid")
	if err != fault.Invalid {
		t.Fatalf("invalid cursor returned %v", err)
	}
	var version, seq int64
	check(t, s.pool.QueryRow(ctx, `SELECT context_version,event_seq FROM conversations WHERE id=$1`, conversation).Scan(&version, &seq))
	_, err = s.ClearHistory(ctx, user, conversation, DeleteHistory{Version: version, Through: seq, Key: id()})
	check(t, err)
	empty, err = s.Suggestions(ctx, user, "")
	check(t, err)
	if len(empty["items"].([]Message)) != 0 {
		t.Fatal("cleared suggestion remained visible")
	}
}

func TestReviewApprovalReceiptsContainMetadataOnly(t *testing.T) {
	for _, action := range []string{"calendar", "reminder"} {
		for _, choice := range []string{"allow", "deny"} {
			t.Run(action+"_"+choice, func(t *testing.T) {
				ctx, s, user, _ := fixture(t)
				var approval Approval
				if action == "calendar" {
					_, _, approval = acceptanceCalendar(t, ctx, s, user)
				} else {
					conversation, err := s.CreateConversation(ctx, user, id())
					check(t, err)
					_, err = s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "TEST_REMINDER"})
					check(t, err)
					work(t, ctx, s, "agent-shared", s.Main)
					page, err := s.Approvals(ctx, user, "pending", "")
					check(t, err)
					approval = page["items"].([]Approval)[0]
				}
				request := Decision{Version: approval.Version, Choice: choice, Key: id()}
				var first string
				for attempt := 0; attempt < 2; attempt++ {
					response, err := s.Decide(ctx, user, approval.ID, request)
					check(t, err)
					if _, present := response["arguments"]; present {
						t.Fatal("approval receipt retained plaintext operation arguments")
					}
					for _, key := range []string{"approval_id", "version", "operation_id", "arguments_digest", "state", "expires_at_ms"} {
						if response[key] == nil {
							t.Fatalf("approval receipt omitted required metadata %s", key)
						}
					}
					encoded, err := json.Marshal(response)
					check(t, err)
					if attempt == 0 {
						first = string(encoded)
					} else if first != string(encoded) {
						t.Fatal("approval replay changed its metadata receipt")
					}
				}
				if acceptanceCount(t, ctx, s, `SELECT count(*) FROM product_commands WHERE user_id=$1 AND response ? 'arguments'`, user.UserID) != 0 {
					t.Fatal("persisted approval receipt retained plaintext operation arguments")
				}
				page, err := s.Approvals(ctx, user, "", "")
				check(t, err)
				if len(page["items"].([]Approval)[0].Arguments) == 0 {
					t.Fatal("authorized approval reads lost their operation arguments")
				}
			})
		}
	}
}
