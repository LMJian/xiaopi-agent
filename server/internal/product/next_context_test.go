package product

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"personal-agent/server/internal/agent"
)

type oversizedContextTool struct{}

func (oversizedContextTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "synthetic", Desc: strings.Repeat("x", 65536), ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{})}, nil
}

func TestNextContextCompleteTurnsAndWireBudget(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	var sources []string
	for i := 0; i < 20; i++ {
		u, a := id(), id()
		sources = append(sources, u)
		for _, m := range []struct {
			id, role, reply, text string
			seq                   int
		}{
			{u, "user", "", fmt.Sprintf("history-user-%02d ", i) + strings.Repeat("h", 2000), i*2 + 1},
			{a, "assistant", u, fmt.Sprintf("history-answer-%02d ", i) + strings.Repeat("a", 2000), i*2 + 2},
		} {
			body, err := s.seal(user.UserID, conversation.ID, "message:"+m.id, []byte(m.text))
			check(t, err)
			_, err = s.pool.Exec(ctx, `INSERT INTO messages(id,user_id,conversation_id,role,seq,reply_to,body) VALUES($1,$2,$3,$4,$5,NULLIF($6,'')::uuid,$7)`, m.id, user.UserID, conversation.ID, m.role, m.seq, m.reply, body)
			check(t, err)
		}
	}
	_, err = s.pool.Exec(ctx, `UPDATE conversations SET event_seq=40 WHERE id=$1`, conversation.ID)
	check(t, err)
	for i := 0; i < 4; i++ {
		memory := id()
		body, err := s.seal(user.UserID, memory, "memory", []byte("alpha preference "+strings.Repeat("m", 1000)))
		check(t, err)
		_, err = s.pool.Exec(ctx, `INSERT INTO memories(id,user_id,content,origin,status,source_message_id,source_conversation_id) VALUES($1,$2,$3,'user_explicit','active',$4,$5)`, memory, user.UserID, body, sources[i], conversation.ID)
		check(t, err)
	}
	text := "alpha " + strings.Repeat("中", 7000)
	accepted, err := s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: text})
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil || lease.Profile != "main" {
		t.Fatal("current main profile was not persisted")
	}
	future := id()
	futureBody, err := s.seal(user.UserID, conversation.ID, "message:"+future, []byte("future-private-marker"))
	check(t, err)
	_, err = s.pool.Exec(ctx, `INSERT INTO messages(id,user_id,conversation_id,role,seq,body) VALUES($1,$2,$3,'user',999,$4)`, future, user.UserID, conversation.ID, futureBody)
	check(t, err)
	tools := []tool.BaseTool{&calendarTool{}, &memoryTool{}, &reminderTool{}}
	messages, current, _, err := s.mainContext(ctx, *lease, conversation.ID, accepted.UserMessageID, 41, tools)
	check(t, err)
	if current != text || messages[len(messages)-1].Content != text {
		t.Fatal("current input was truncated or displaced")
	}
	encoded, err := s.model.encodeRequest(messages)
	check(t, err)
	if len(encoded) > 32*1024 || strings.Contains(string(encoded), "future-private-marker") {
		t.Fatal("context crossed its wire/sequence boundary")
	}
	users, answers := 0, 0
	for _, m := range messages {
		if strings.HasPrefix(m.Content, "history-user-") {
			users++
		}
		if strings.HasPrefix(m.Content, "history-answer-") {
			answers++
		}
	}
	if users != answers || users == 0 || users > 6 {
		t.Fatal("context kept incomplete or excessive turns")
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM context_manifests WHERE run_id=$1`, lease.RunID) != 0 {
		t.Fatal("trimmed memory was written to the context manifest")
	}
	// Tools share the exact outbound encoding path and count toward the hard cap.
	_, _, _, err = s.mainContext(ctx, *lease, conversation.ID, accepted.UserMessageID, 41, []tool.BaseTool{oversizedContextTool{}})
	if err == nil {
		t.Fatal("required tool schema crossed the hard cap")
	}
}

func TestNextContextActualOutboundBoundary(t *testing.T) {
	ctx, s, _, _ := fixture(t)
	requests, maxBytes := 0, 0
	s.model.http.Transport = responseFixture(func(r *http.Request) (*http.Response, error) {
		requests++
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		if len(raw) > maxBytes {
			maxBytes = len(raw)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"content":"synthetic"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":10}}`))}, nil
	})
	input := []*schema.Message{schema.UserMessage("")}
	base, err := s.model.encodeRequest(input)
	check(t, err)
	input[0].Content = strings.Repeat("a", 65536-len(base))
	_, err = s.model.Generate(ctx, input)
	check(t, err)
	if requests != 1 || maxBytes != 65536 {
		t.Fatal("exact actual JSON boundary was not observed")
	}
	input[0].Content += "a"
	_, err = s.model.Generate(ctx, input)
	if err == nil || requests != 1 {
		t.Fatal("oversized request reached HTTP")
	}
	_, err = s.model.Generate(ctx, []*schema.Message{schema.ToolMessage(strings.Repeat("中", 22000), "synthetic-call")}, model.WithTools([]*schema.ToolInfo{{Name: "synthetic", ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{})}}))
	if err == nil || requests != 1 {
		t.Fatal("later tool result bypassed actual wire cap")
	}
	metrics, _ := json.Marshal(map[string]int{"max_wire_bytes": maxBytes})
	t.Logf("NEXT_CONTEXT_METRICS %s", metrics)
}

func TestNextContextResumeAfterRestart(t *testing.T) {
	ctx, s, user, device := fixture(t)
	_, accepted, approval := acceptanceCalendar(t, ctx, s, user)
	var persisted string
	check(t, s.pool.QueryRow(ctx, `SELECT profile FROM runs WHERE id=$1`, accepted.RunID).Scan(&persisted))
	if persisted != mainProfile {
		t.Fatal("wrong durable context profile")
	}
	command := acceptanceCommand(t, ctx, s, user, device, approval)
	permit, err := s.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
	check(t, err)
	if permit["granted"] != true {
		t.Fatal("missing execution permit")
	}
	result := CommandResult{Operation: command.Operation, Digest: command.Digest, State: "succeeded", Result: Object{"verified": true}, Key: id()}
	_, err = s.Result(ctx, device, command.ID, result)
	check(t, err)
	// Reconstruct the service/runtime to discard in-memory state.
	resumed := New(s.pool, s.auth, agent.New(s.pool, s.auth, s.key), s.key)
	resumed.model = s.model
	resumed.push = nil
	work(t, ctx, resumed, "agent-shared", resumed.Main)
	work(t, ctx, resumed, "control", resumed.Publish)
	_, err = resumed.Result(ctx, device, command.ID, result)
	check(t, err)
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'`, accepted.RunID) != 1 {
		t.Fatal("checkpoint recovery duplicated or lost publication")
	}
	replay, err := resumed.StartCommand(ctx, device, command.ID, CommandStart{Operation: command.Operation, Digest: command.Digest})
	check(t, err)
	if replay["granted"] != false {
		t.Fatal("checkpoint replay granted a second external write")
	}
}
