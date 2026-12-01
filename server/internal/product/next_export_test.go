package product

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"personal-agent/server/internal/fault"
)

func nextExportMemory(t *testing.T, s *Service, user Session, conversation, content string) string {
	t.Helper()
	ctx := t.Context()
	memory, message := id(), id()
	cipher, err := s.seal(user.UserID, conversation, "message:"+message, []byte("Synthetic explicit preference"))
	check(t, err)
	_, err = s.pool.Exec(ctx, `INSERT INTO messages(id,user_id,conversation_id,role,seq,body) VALUES($1,$2,$3,'user',(SELECT COALESCE(max(seq),0)+1 FROM messages WHERE conversation_id=$3),$4)`, message, user.UserID, conversation, cipher)
	check(t, err)
	cipher, err = s.seal(user.UserID, memory, "memory", []byte(content))
	check(t, err)
	_, err = s.pool.Exec(ctx, `INSERT INTO memories(id,user_id,content,origin,status,source_message_id,source_conversation_id) VALUES($1,$2,$3,'user_explicit','active',$4,$5)`, memory, user.UserID, cipher, message, conversation)
	check(t, err)
	return memory
}
func TestNextExportSnapshotSelectionAndFences(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	empty, err := s.ExportMemories(ctx, user, ExportMemories{})
	check(t, err)
	if !strings.Contains(string(empty), "共 0 条") {
		t.Fatal("empty export invalid")
	}
	text := "![remote](https://example.invalid/track)\n<script>synthetic</script>\n```\n`````````\nend"
	first := nextExportMemory(t, s, user, conversation.ID, text)
	second := nextExportMemory(t, s, user, conversation.ID, "Current confirmed value")
	candidate := nextExportMemory(t, s, user, conversation.ID, "Hidden candidate")
	_, err = s.pool.Exec(ctx, `UPDATE memories SET status='candidate' WHERE id=$1`, candidate)
	check(t, err)
	epoch := acceptanceCount(t, ctx, s, `SELECT memory_epoch FROM user_control WHERE user_id=$1`, user.UserID)
	data, err := s.ExportMemories(ctx, user, ExportMemories{IDs: []string{first, first}})
	check(t, err)
	if !strings.Contains(string(data), "共 1 条") || !strings.Contains(string(data), "``````````plaintext\n"+text+"\n``````````") || strings.Contains(string(data), "Current confirmed value") {
		t.Fatal("dedup, selection or plaintext fence failed")
	}
	all, err := s.ExportMemories(ctx, user, ExportMemories{})
	check(t, err)
	if !strings.Contains(string(all), "共 2 条") || strings.Contains(string(all), "Hidden candidate") {
		t.Fatal("all export included unconfirmed content")
	}
	for _, missing := range []string{candidate, id(), "malformed"} {
		out, err := s.ExportMemories(ctx, user, ExportMemories{IDs: []string{first, missing}})
		if !errors.Is(err, fault.NotFound) || out != nil {
			t.Fatal("unreadable selection returned partial file")
		}
	}
	_, err = s.pool.Exec(ctx, `UPDATE memories SET status='revoked',content=NULL WHERE id=$1`, second)
	check(t, err)
	_, err = s.ExportMemories(ctx, user, ExportMemories{IDs: []string{second}})
	if !errors.Is(err, fault.NotFound) {
		t.Fatal("revoked memory exported")
	}
	// Fail after an earlier selected item has already been encoded. The caller
	// still receives no bytes because HTTP transmission follows the transaction.
	_, err = s.pool.Exec(ctx, `UPDATE memories SET content='broken'::bytea WHERE id=$1`, first)
	check(t, err)
	broken, err := s.ExportMemories(ctx, user, ExportMemories{})
	if err == nil || broken != nil {
		t.Fatal("decryption error produced a partial export")
	}
	if acceptanceCount(t, ctx, s, `SELECT count(*) FROM runs`) != 0 || acceptanceCount(t, ctx, s, `SELECT count(*) FROM tool_operations`) != 0 || acceptanceCount(t, ctx, s, `SELECT memory_epoch FROM user_control WHERE user_id=$1`, user.UserID) != epoch {
		t.Fatal("export wrote business state")
	}
}
func TestNextExportCountAndFinalByteBoundaries(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	ids := []string{}
	for i := 0; i < 100; i++ {
		ids = append(ids, nextExportMemory(t, s, user, conversation.ID, "Synthetic confirmed preference"))
	}
	data, err := s.ExportMemories(ctx, user, ExportMemories{})
	check(t, err)
	if !strings.Contains(string(data), "共 100 条") {
		t.Fatal("100 item boundary failed")
	}
	extra := nextExportMemory(t, s, user, conversation.ID, "Item 101")
	_, err = s.ExportMemories(ctx, user, ExportMemories{})
	var limit *fault.Error
	if !errors.As(err, &limit) || limit.Status != 413 {
		t.Fatal("all selection did not detect 101st row")
	}
	_, err = s.ExportMemories(ctx, user, ExportMemories{IDs: append(ids, extra)})
	if !errors.As(err, &limit) || limit.Status != 413 {
		t.Fatal("explicit 101 accepted")
	}
	_, err = s.ExportMemories(ctx, user, ExportMemories{IDs: ids})
	check(t, err)
	// Use normal-sized confirmed bodies and tune the last body so the actual API
	// output, including all fixed metadata and fences, reaches the exact byte cap.
	selected := ids[:32]
	for i, memory := range selected {
		content := strings.Repeat("a", 8192)
		if i == 31 {
			content = "a"
		}
		cipher, err := s.seal(user.UserID, memory, "memory", []byte(content))
		check(t, err)
		_, err = s.pool.Exec(ctx, `UPDATE memories SET content=$2 WHERE id=$1`, memory, cipher)
		check(t, err)
	}
	data, err = s.ExportMemories(ctx, user, ExportMemories{IDs: selected})
	check(t, err)
	remaining := memoryExportLimit - len(data)
	if remaining < 0 || remaining+2 > 8192 {
		t.Fatal("invalid boundary fixture")
	}
	body := bytes.Repeat([]byte("b"), remaining+1)
	cipher, err := s.seal(user.UserID, selected[31], "memory", body)
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE memories SET content=$2 WHERE id=$1`, selected[31], cipher)
	check(t, err)
	data, err = s.ExportMemories(ctx, user, ExportMemories{IDs: selected})
	check(t, err)
	if len(data) != memoryExportLimit {
		t.Fatalf("final Markdown boundary %d", len(data))
	}
	t.Logf("NEXT_EXPORT_METRICS {\"max_bytes\":%d}", len(data))
	cipher, err = s.seal(user.UserID, selected[31], "memory", append(body, 'c'))
	check(t, err)
	_, err = s.pool.Exec(ctx, `UPDATE memories SET content=$2 WHERE id=$1`, selected[31], cipher)
	check(t, err)
	rejected, err := s.ExportMemories(ctx, user, ExportMemories{IDs: selected})
	if !errors.As(err, &limit) || limit.Status != 413 || rejected != nil {
		t.Fatal("one byte overflow produced partial output")
	}
}
