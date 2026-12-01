package product

import (
	"bytes"
	"errors"
	"testing"

	"personal-agent/server/internal/fault"
)

func TestNextExportConcurrentRevocationAndSession(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	memory := nextExportMemory(t, s, user, conversation.ID, "Synthetic point-in-time preference")
	original, err := s.ExportMemories(ctx, user, ExportMemories{IDs: []string{memory}})
	check(t, err)
	barrier := make(chan struct{})
	exported := make(chan []byte, 1)
	failures := make(chan error, 2)
	go func() {
		<-barrier
		data, err := s.ExportMemories(ctx, user, ExportMemories{})
		exported <- data
		failures <- err
	}()
	go func() {
		<-barrier
		_, err := s.MutateMemory(ctx, user, memory, UpdateMemory{Version: 1, Key: id()}, true)
		failures <- err
	}()
	close(barrier)
	check(t, <-failures)
	check(t, <-failures)
	raced := <-exported
	if !bytes.Contains(raced, []byte("共 0 条")) && !bytes.Contains(raced, []byte("共 1 条")) {
		t.Fatal("concurrent snapshot was partial")
	}
	if !bytes.Contains(original, []byte("Synthetic point-in-time preference")) {
		t.Fatal("exported snapshot was changed after revocation")
	}
	after, err := s.ExportMemories(ctx, user, ExportMemories{})
	check(t, err)
	if bytes.Contains(after, []byte("Synthetic point-in-time preference")) {
		t.Fatal("revocation committed before snapshot but content exported")
	}
	check(t, s.auth.Logout(ctx, user))
	out, err := s.ExportMemories(ctx, user, ExportMemories{})
	if !errors.Is(err, fault.Unauthorized) || out != nil {
		t.Fatal("revoked Session received export data")
	}
}
