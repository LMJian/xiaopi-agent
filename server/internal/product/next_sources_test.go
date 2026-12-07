package product

import (
	"encoding/json"
	"errors"
	"personal-agent/server/internal/testutil"
	"testing"

	"personal-agent/server/internal/fault"
)

func nextConfirmedMemory(t *testing.T, s *Service, user Session, content string) (Memory, string, string) {
	t.Helper()
	ctx := t.Context()
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	accepted, err := s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "Original synthetic preference source"})
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil {
		t.Fatal("missing source run")
	}
	raw, _ := json.Marshal(Object{"content": "synthetic preference"})
	_, err = (&memoryTool{s: s, lease: *lease}).InvokableRun(ctx, string(raw))
	check(t, err)
	memory, err := s.memoryRow(s.pool.QueryRow(ctx, `SELECT `+memoryColumns+` FROM memories WHERE user_id=$1 AND source_message_id=$2`, user.UserID, accepted.UserMessageID), user.UserID)
	check(t, err)
	confirmed, err := s.MutateMemory(ctx, user, memory.ID, UpdateMemory{Version: memory.Version, Content: content, Key: id()}, false)
	check(t, err)
	check(t, s.runtime.Finish(ctx, *lease, nil, nil))
	return confirmed.(Memory), conversation.ID, accepted.UserMessageID
}

func TestNextMemorySourcesSnapshotAndInvalidation(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	memory, conversation, message := nextConfirmedMemory(t, s, user, "Confirmed synthetic preference")
	epoch := acceptanceCount(t, ctx, s, `SELECT memory_epoch FROM user_control WHERE user_id=$1`, user.UserID)
	before := acceptanceCount(t, ctx, s, `SELECT count(*) FROM runs`)
	sources, err := s.MemorySources(ctx, user, memory.ID)
	check(t, err)
	item := sources["items"].([]Object)[0]
	if sources["memory_version"] != memory.Version || item["availability"] != "available" || item["conversation_id"] != conversation || item["message_id"] != message {
		t.Fatal("source snapshot did not reflect the current owned memory")
	}
	corrected, err := s.MutateMemory(ctx, user, memory.ID, UpdateMemory{Version: memory.Version, Content: "Corrected current content", Key: id()}, false)
	check(t, err)
	memory = corrected.(Memory)
	sources, err = s.MemorySources(ctx, user, memory.ID)
	check(t, err)
	if sources["memory_version"] != memory.Version || sources["items"].([]Object)[0]["message_id"] != message {
		t.Fatal("correction rewrote the original source identity")
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM runs`) != before || acceptanceCount(t, ctx, s, `SELECT count(*) FROM model_steps`) != 0 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations`) != 0 || acceptanceCount(t, ctx, s, `SELECT memory_epoch FROM user_control WHERE user_id=$1`, user.UserID) != epoch+1 {
		t.Fatal("source reading wrote business state or invoked a model")
	}
	// The available locator is an observation. A subsequent message read rechecks
	// its visibility after retention has cleared the source body.
	_, err = s.pool.Exec(ctx, `UPDATE messages SET body=NULL WHERE id=$1`, message)
	check(t, err)
	_, err = s.Message(ctx, user, conversation, message)
	if !errors.Is(err, fault.NotFound) {
		t.Fatal("message click reused stale source availability")
	}
	sources, err = s.MemorySources(ctx, user, memory.ID)
	check(t, err)
	item = sources["items"].([]Object)[0]
	if item["availability"] != "unavailable" || len(item) != 2 {
		t.Fatal("unavailable source leaked a locator")
	}
	_, err = s.MutateMemory(ctx, user, memory.ID, UpdateMemory{Version: memory.Version, Key: id()}, true)
	check(t, err)
	_, err = s.MemorySources(ctx, user, memory.ID)
	if !errors.Is(err, fault.NotFound) {
		t.Fatal("revoked memory source remained visible")
	}
}

func TestNextMemorySourcesForeignAndMalformedLinks(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	memory, _, _ := nextConfirmedMemory(t, s, user, "Owned confirmed preference")
	email := id() + "@example.invalid"
	_, err := testutil.CreateAccount(ctx, s.auth.Pool, email)
	check(t, err)
	login, err := testutil.SignIn(ctx, s.auth.Pool, email)
	check(t, err)
	other, err := s.auth.Authenticate(ctx, login["access_token"].(string))
	check(t, err)
	_, err = s.MemorySources(ctx, other, memory.ID)
	if !errors.Is(err, fault.NotFound) {
		t.Fatal("foreign memory was visible")
	}
	foreign, err := s.CreateConversation(ctx, other, id())
	check(t, err)
	accepted, err := s.Post(ctx, other, foreign.ID, PostMessage{ClientID: id(), Content: "foreign private synthetic source"})
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE memories SET source_message_id=$2,source_conversation_id=$3 WHERE id=$1`, memory.ID, accepted.UserMessageID, foreign.ID)
	check(t, err)
	sources, err := s.MemorySources(ctx, user, memory.ID)
	check(t, err)
	item := sources["items"].([]Object)[0]
	if item["availability"] != "unavailable" || len(item) != 2 {
		t.Fatal("malformed source relation exposed another account's IDs")
	}
}
