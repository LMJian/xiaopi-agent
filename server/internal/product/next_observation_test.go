package product

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/jobs"
)

type observationBuffer struct {
	sync.Mutex
	bytes.Buffer
}

func (b *observationBuffer) Write(p []byte) (int, error) {
	b.Lock()
	defer b.Unlock()
	return b.Buffer.Write(p)
}
func (b *observationBuffer) records(t *testing.T) []Object {
	t.Helper()
	b.Lock()
	raw := append([]byte(nil), b.Buffer.Bytes()...)
	b.Unlock()
	var records []Object
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		if len(line) > 0 {
			var row Object
			check(t, json.Unmarshal(line, &row))
			records = append(records, row)
		}
	}
	return records
}
func captureObservation(t *testing.T) *observationBuffer {
	t.Helper()
	buffer := &observationBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buffer, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return buffer
}
func observationCount(rows []Object, event string) int {
	count := 0
	for _, r := range rows {
		if r["msg"] == event {
			count++
		}
	}
	return count
}
func streamObservationResponse(*http.Request) (*http.Response, error) {
	raw := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"合成回复\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":10}}\n\ndata: [DONE]\n\n"
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw))}, nil
}

func TestNextObservationCommitReplayAndRollback(t *testing.T) {
	ctx, s, user, device := fixture(t)
	logs := captureObservation(t)
	s.model.draftEnabled = true
	s.model.http.Transport = responseFixture(streamObservationResponse)
	_, err := s.SaveNotificationToken(ctx, device, NotificationToken{Token: strings.Repeat("ab", 32), Environment: "sandbox", AppVersion: "next-fixture"})
	check(t, err)
	conversation, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	input := PostMessage{ClientID: id(), Content: "private-synthetic-input-marker"}
	accepted, err := s.Post(jobs.WithRequestID(ctx, "synthetic-request-id"), user, conversation.ID, input)
	check(t, err)
	replay, err := s.Post(ctx, user, conversation.ID, input)
	check(t, err)
	if accepted.RunID != replay.RunID {
		t.Fatal("message replay created another run")
	}
	work(t, ctx, s, "agent-shared", s.Main)
	publication, err := s.runtime.Claim(ctx, "control")
	check(t, err)
	if publication == nil || publication.Kind != "publish" {
		t.Fatal("missing publication")
	}
	remove := acceptanceFault(t, "prepared_outputs", "BEFORE", "UPDATE", "NEW.state='committed'")
	_, err = s.Publish(ctx, *publication)
	if err == nil {
		t.Fatal("expected publication rollback")
	}
	if observationCount(logs.records(t), "publication_committed") != 0 {
		t.Fatal("rolled back publication emitted a committed event")
	}
	remove()
	_, err = s.Publish(ctx, *publication)
	check(t, err)
	check(t, s.runtime.Finish(ctx, *publication, nil, nil))
	var message string
	check(t, s.pool.QueryRow(ctx, "SELECT id::text FROM messages WHERE source_run_id=$1 AND role='assistant'", accepted.RunID).Scan(&message))
	receipt := MessageReceipt{Message: message, Version: 1, Stage: "stored", Observed: time.Now().UnixMilli()}
	displayed := receipt
	displayed.Stage = "displayed"
	_, err = s.MessageReceipts(ctx, device, []MessageReceipt{receipt, displayed, receipt})
	check(t, err)
	work(t, ctx, s, "control", s.Notify)
	rows := logs.records(t)
	for name, want := range map[string]int{"run_queued": 1, "model_started": 1, "model_finished": 1, "draft_first_committed": 1, "publication_committed": 1, "receipt_recorded": 2, "notification_finished": 1} {
		if got := observationCount(rows, name); got != want {
			t.Fatalf("%s got %d want %d", name, got, want)
		}
	}
	for _, r := range rows {
		if r["msg"] == "receipt_recorded" && r["run_id"] != accepted.RunID {
			t.Fatal("receipt lost its source run")
		}
		if r["msg"] == "run_queued" && r["request_id"] != "synthetic-request-id" {
			t.Fatal("request correlation missing")
		}
	}
	raw, _ := json.Marshal(rows)
	if bytes.Contains(raw, []byte(input.Content)) || bytes.Contains(raw, []byte(strings.Repeat("ab", 32))) {
		t.Fatal("diagnostic log contains synthetic private content")
	}
	if n := acceptanceCount(t, ctx, s, "SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'", accepted.RunID); n != 1 {
		t.Fatal("publication duplicated the durable result")
	}
}

func TestNextObservationCachedModel(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	logs := captureObservation(t)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	accepted, err := s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: "cached synthetic input"})
	check(t, err)
	lease, err := s.runtime.Claim(ctx, "agent-shared")
	check(t, err)
	if lease == nil {
		t.Fatal("missing lease")
	}
	pricing := s.model.pricing
	pricing.Version = lease.Profile
	m := &agent.BudgetedModel{Runtime: s.runtime, Lease: *lease, Inner: s.model, Pricing: pricing, ModelID: s.model.name}
	trace := jobs.WithObservation(ctx, *lease)
	input := []*schema.Message{schema.UserMessage("cached synthetic input")}
	_, err = m.Generate(trace, input)
	check(t, err)
	_, err = m.Generate(trace, input)
	check(t, err)
	rows := logs.records(t)
	if observationCount(rows, "model_started") != 1 || observationCount(rows, "model_finished") != 2 {
		t.Fatal("cached result counted as a second real model request")
	}
	reused := 0
	for _, r := range rows {
		if r["result"] == "reused" {
			reused++
		}
	}
	if reused != 1 || acceptanceCount(t, ctx, s, "SELECT count(*) FROM model_steps WHERE run_id=$1", accepted.RunID) != 1 {
		t.Fatal("model cache correlation incorrect")
	}
	check(t, s.runtime.Finish(ctx, *lease, nil, nil))
}

type failingObservationWriter struct{}

func (failingObservationWriter) Write([]byte) (int, error) {
	return 0, fmt.Errorf("synthetic diagnostic sink failure")
}

func TestNextObservationSinkFailureAndDataset(t *testing.T) {
	ctx, s, user, _ := fixture(t)
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(failingObservationWriter{}, nil)))
	defer slog.SetDefault(previous)
	s.model.draftEnabled = true
	s.model.http.Transport = responseFixture(streamObservationResponse)
	conv, err := s.CreateConversation(ctx, user, id())
	check(t, err)
	var durations []float64
	for i := 0; i < 30; i++ {
		content := "synthetic short input"
		if i >= 20 {
			content = strings.Repeat("合成", 3500)
		}
		started := time.Now()
		accepted, err := s.Post(ctx, user, conv.ID, PostMessage{ClientID: id(), Content: content})
		check(t, err)
		work(t, ctx, s, "agent-shared", s.Main)
		work(t, ctx, s, "control", s.Publish)
		if acceptanceCount(t, ctx, s, "SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant' AND body IS NOT NULL", accepted.RunID) != 1 {
			t.Fatal("diagnostic sink failure changed publication")
		}
		durations = append(durations, float64(time.Since(started).Microseconds())/1000)
	}
	sort.Float64s(durations)
	result, _ := json.Marshal(Object{"samples": 30, "short": 20, "long": 10, "p50_ms": durations[14], "p95_ms": durations[28], "diagnostic_sink_failure_ignored": true})
	fmt.Printf("NEXT_OBSERVATION_BASELINE %s\n", result)
}
