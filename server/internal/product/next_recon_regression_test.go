package product

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestNextConversationPagesRespectWireBudget(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	content := strings.Repeat("步", 8192)
	acceptedIDs := make(map[string]bool)
	for range 32 {
		message, err := s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: content})
		check(t, err)
		acceptedIDs[message.UserMessageID] = true
	}
	const iosLimit = 1_048_576
	cursor := ""
	var seen []Message
	for page := 0; ; page++ {
		if page >= 32 {
			t.Fatal("snapshot pages did not advance")
		}
		snapshot, err := s.Snapshot(ctx, user, conversation.ID, cursor, "")
		check(t, err)
		wire, err := json.Marshal(snapshot)
		check(t, err)
		if len(wire) > iosLimit {
			t.Fatalf("snapshot page %d: %d bytes exceeds the iOS limit", page, len(wire))
		}
		seen = append(seen, snapshot["messages"].([]Message)...)
		cursor, _ = snapshot["next_cursor"].(string)
		if cursor == "" {
			break
		}
	}
	if len(seen) != 32 {
		t.Fatalf("read %d of 32 accepted messages", len(seen))
	}
	for _, message := range seen {
		if !acceptedIDs[message.ID] || message.Text != content {
			t.Fatal("snapshot lost or changed an accepted message")
		}
		delete(acceptedIDs, message.ID)
	}
	var after int64
	for received := 0; received < len(seen); {
		events, err := s.Events(ctx, user, conversation.ID, after)
		check(t, err)
		wire := SSE(events)
		if len(wire) > iosLimit {
			t.Fatalf("SSE after %d exceeds iOS limit: %d bytes", after, len(wire))
		}
		var advanced bool
		for _, frame := range strings.Split(string(wire), "\n\n") {
			for _, line := range strings.Split(frame, "\n") {
				if data, ok := strings.CutPrefix(line, "data: "); ok {
					var event Event
					check(t, json.Unmarshal([]byte(data), &event))
					if event.Seq <= after {
						t.Fatal("SSE cursor did not advance")
					}
					after, advanced = event.Seq, true
					if event.Kind == "message_committed" {
						if got := event.Payload["message_id"]; got != seen[received].ID {
							t.Fatalf("unexpected message event %v", got)
						}
						received++
					}
				}
			}
		}
		if !advanced {
			t.Fatal("SSE skipped remaining messages")
		}
	}
}

func TestNextConversationIncrementalReadOnLongHistory(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	batch := &pgx.Batch{}
	for seq := 1; seq <= 4097; seq++ {
		mid := id()
		body, err := s.seal(user.UserID, conversation.ID, "message:"+mid, []byte("合成历史"))
		check(t, err)
		batch.Queue(`INSERT INTO messages(id,user_id,conversation_id,role,seq,body)
            VALUES($1,$2,$3,'assistant',$4,$5)`, mid, user.UserID, conversation.ID, seq, body)
	}
	batch.Queue(`UPDATE conversations SET event_seq=4097 WHERE id=$1`, conversation.ID)
	check(t, s.pool.SendBatch(ctx, batch).Close())

	page, err := s.Snapshot(ctx, user, conversation.ID, "", "4096")
	check(t, err)
	messages := page["messages"].([]Message)
	if len(messages) != 1 || messages[0].Seq != 4097 {
		t.Fatalf("incremental read returned %d rows", len(messages))
	}
	accepted, err := s.Post(ctx, user, conversation.ID, PostMessage{ClientID: id(), Content: "新消息"})
	check(t, err)
	page, err = s.Snapshot(ctx, user, conversation.ID, "", "4097")
	check(t, err)
	messages = page["messages"].([]Message)
	if len(messages) != 1 || messages[0].ID != accepted.UserMessageID {
		t.Fatal("new message was not readable after the old history")
	}
	through := page["snapshot_seq"].(int64)
	version := page["context_version"].(int64)
	_, err = s.ClearHistory(ctx, user, conversation.ID, DeleteHistory{Version: version, Through: through, Key: id()})
	check(t, err)
	page, err = s.Snapshot(ctx, user, conversation.ID, "", fmt.Sprint(through))
	check(t, err)
	if page["context_version"] != version+1 || len(page["messages"].([]Message)) != 0 {
		t.Fatal("incremental response did not invalidate prior history")
	}
}

func TestNextSharedWatchFanoutDrainsAfterTheFirstBatch(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	for range 129 {
		acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
	}
	cfg := acceptanceConfig(t, ctx, s, device)
	if len(cfg.Upserts) != 1 {
		t.Fatalf("expected one shared Watch, got %d", len(cfg.Upserts))
	}
	acceptanceReceipt(t, ctx, s, device, cfg, 1, "running")
	now := time.Now().UTC()
	event := DeviceEvent{ID: id(), Watch: cfg.Upserts[0].ID, Revision: cfg.Revision,
		At: now.UnixMilli(), Window: now.Format("2006-01-02"), Data: Object{"matched": true}}
	first, err := s.Ingest(ctx, device, []DeviceEvent{event})
	check(t, err)
	if first[0]["status"] != "accepted" {
		t.Fatalf("expected accepted, got %v", first)
	}
	for range 129 {
		work(t, ctx, s, "control", s.Dispatch)
	}
	replay, err := s.Ingest(ctx, device, []DeviceEvent{event})
	check(t, err)
	if replay[0]["status"] != "duplicate" {
		t.Fatal("event replay should be idempotent")
	}
	pending := acceptanceCount(t, ctx, s, "SELECT count(*) FROM event_dispatches WHERE state='pending'")
	dispatched := acceptanceCount(t, ctx, s, "SELECT count(*) FROM event_dispatches WHERE state='dispatched'")
	if pending != 0 || dispatched != 129 {
		t.Fatalf("dispatched %d, still pending %d", dispatched, pending)
	}
}

func TestNextMaintenanceRecoversUnscheduledDispatch(t *testing.T) {
	ctx, s, user, device := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	acceptanceReminder(t, ctx, s, user, device, conversation.ID, acceptanceStepRule)
	cfg := acceptanceConfig(t, ctx, s, device)
	acceptanceReceipt(t, ctx, s, device, cfg, 1, "running")
	now := time.Now().UTC()
	event := DeviceEvent{ID: id(), Watch: cfg.Upserts[0].ID, Revision: cfg.Revision,
		At: now.UnixMilli(), Window: now.Format("2006-01-02"), Data: Object{"matched": true}}
	result, err := s.Ingest(ctx, device, []DeviceEvent{event})
	check(t, err)
	if result[0]["status"] != "accepted" {
		t.Fatal("device event was not accepted")
	}
	// Represent a pending row persisted without a job by the previous binary.
	tag, err := s.pool.Exec(ctx, "DELETE FROM jobs WHERE user_id=$1 AND kind='dispatch'", user.UserID)
	check(t, err)
	if tag.RowsAffected() != 1 {
		t.Fatal("expected one queued dispatch job before the fault")
	}
	restarted := New(s.pool, s.auth, s.runtime, s.key)
	check(t, restarted.maintain(ctx))
	work(t, ctx, restarted, "control", restarted.Dispatch)
	if acceptanceCount(t, ctx, restarted, "SELECT count(*) FROM event_dispatches WHERE state='dispatched'") != 1 {
		t.Fatal("maintenance did not recover the unscheduled dispatch")
	}
}
