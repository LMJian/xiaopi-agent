package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/product"
)

// This opt-in fixture runs the production Hertz server and workers against a disposable database.
// Only model HTTP responses and explicitly requested device/network faults are controlled here.
func TestUISimulatorFixture(t *testing.T) {
	if os.Getenv("UI_FIXTURE_SERVER") != "1" {
		t.Skip("started by scripts/check-ui.py")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool, err := pgxpool.New(ctx, os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	key, err := base64.StdEncoding.DecodeString(os.Getenv("APP_DATA_KEY"))
	if err != nil {
		t.Fatal(err)
	}
	account := auth.New(pool)
	owner, err := account.CreateUser(ctx, os.Getenv("UI_TEST_EMAIL"), os.Getenv("UI_TEST_PASSWORD"))
	if err != nil {
		t.Fatal(err)
	}

	model := httptest.NewTLSServer(http.HandlerFunc(uiModelResponse))
	defer model.Close()
	roots := x509.NewCertPool()
	roots.AddCert(model.Certificate())
	modelAddress := strings.TrimPrefix(model.URL, "https://")
	original := http.DefaultTransport
	transport := original.(*http.Transport).Clone()
	transport.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "api.deepseek.com:443" {
			return nil, fmt.Errorf("fixture rejects unexpected TLS destination")
		}
		dialer := tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}}
		return dialer.DialContext(ctx, network, modelAddress)
	}
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = original; transport.CloseIdleConnections() }()
	address := os.Getenv("HTTP_ADDR")
	serviceURL := "http://" + address
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, address, pool, key) }()
	var offline atomic.Bool
	upstream, _ := url.Parse(serviceURL)
	reverse := httputil.NewSingleHostReverseProxy(upstream)
	clientServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() {
			http.Error(w, "synthetic network unavailable", http.StatusServiceUnavailable)
			return
		}
		reverse.ServeHTTP(w, r)
	}))
	defer clientServer.Close()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var body map[string]string
		if r.Method == "POST" {
			_ = json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body)
		}
		fail := func(err error) {
			w.WriteHeader(500)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		}
		switch r.URL.Path {
		case "/status":
			counts := map[string]int{}
			for key, query := range map[string]string{
				"assistant_messages":      `SELECT count(*) FROM messages WHERE user_id=$1 AND role='assistant' AND body IS NOT NULL`,
				"legacy_limits_preserved": `SELECT count(*) FROM tasks WHERE user_id=$1 AND kind='event' AND version>1 AND max_delay_ms=119999 AND mod(extract(milliseconds FROM expires_at)::integer,1000)=123`,
				"completed_tasks":         `SELECT count(*) FROM tasks WHERE user_id=$1 AND lifecycle_state='completed'`,
				"active_users":            `SELECT count(*) FROM users WHERE id=$1 AND active`,
				"canceled_runs":           `SELECT count(*) FROM runs WHERE user_id=$1 AND state='canceled'`,
				"active_memories":         `SELECT count(*) FROM memories WHERE user_id=$1 AND status='active'`,
				"published_suggestions":   `SELECT count(*) FROM candidates c JOIN tasks t ON t.id=c.task_id WHERE c.user_id=$1 AND c.state='published' AND t.topic_key='task-review'`,
				"pending_approvals":       `SELECT count(*) FROM approvals WHERE user_id=$1 AND state='pending'`,
				"ready_calendar":          `SELECT count(*) FROM tool_operations WHERE user_id=$1 AND action='calendar.create' AND state='ready'`,
				"calendar_unknown":        `SELECT count(*) FROM tool_operations WHERE user_id=$1 AND action='calendar.create' AND state='unknown'`,
				"calendar_success":        `SELECT count(*) FROM tool_operations WHERE user_id=$1 AND action='calendar.create' AND state='succeeded'`,
			} {
				var n int
				if err := pool.QueryRow(ctx, query, owner).Scan(&n); err != nil {
					fail(err)
					return
				}
				counts[key] = n
			}
			_ = json.NewEncoder(w).Encode(counts)
		case "/legacy-task-limits":
			tag, err := pool.Exec(ctx, `UPDATE tasks SET max_delay_ms=119999,expires_at=date_trunc('second',expires_at)+interval '123 milliseconds'
                WHERE user_id=$1 AND kind='event' AND lifecycle_state='open'`, owner)
			if err != nil {
				fail(err)
				return
			}
			if tag.RowsAffected() != 1 {
				fail(fmt.Errorf("expected exactly one open synthetic reminder"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"loaded_legacy_values": true})
		case "/topic-due":
			_, err := pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second' WHERE user_id=$1`, owner)
			if err != nil {
				fail(err)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"scheduled": true})
		case "/network":
			offline.Store(body["state"] == "offline")
			_ = json.NewEncoder(w).Encode(map[string]bool{"offline": offline.Load()})
		case "/calendar-unknown":
			tag, err := pool.Exec(ctx, `UPDATE tool_operations SET state='executing',expires_at=now()-interval '1 second' WHERE user_id=$1 AND action='calendar.create' AND state='ready'`, owner)
			if err != nil {
				fail(err)
				return
			}
			if tag.RowsAffected() != 1 {
				fail(fmt.Errorf("expected exactly one ready calendar operation"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"injected": true})
		case "/matched-event":
			if err := uiMatchedEvent(ctx, pool, owner, serviceURL); err != nil {
				fail(err)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"accepted": true})
		case "/stop":
			_ = json.NewEncoder(w).Encode(map[string]bool{"stopping": true})
			time.AfterFunc(100*time.Millisecond, cancel)
		default:
			w.WriteHeader(404)
		}
	}))
	defer control.Close()
	ready, _ := json.Marshal(map[string]string{"service_url": clientServer.URL, "control_url": control.URL, "model": "deterministic HTTP fixture"})
	if err = os.WriteFile(os.Getenv("UI_FIXTURE_READY_FILE"), ready, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func uiModelResponse(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Stream   bool `json:"stream"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 128<<10)).Decode(&request) != nil {
		w.WriteHeader(400)
		return
	}
	system, user := "", ""
	if len(request.Messages) > 0 {
		system = request.Messages[0].Content
	}
	for _, message := range request.Messages {
		if message.Role == "user" && !strings.HasPrefix(message.Content, "Reference data") {
			user = message.Content
		}
	}
	answeredTool := len(request.Messages) > 0 && request.Messages[len(request.Messages)-1].Role == "tool"
	content := "## 从轻松的安排开始\n先说三点，再展开细节。\n- 选择一个容易坚持的时间。\n- 从十分钟开始。\n- 完成后再调整下一步。"
	var call map[string]any
	switch {
	case strings.Contains(system, "read-only Main Agent review"):
		content = "SEND"
	case strings.Contains(system, "single short"):
		content = "结合已确认偏好，可以把下一步安排放进一个容易记住的时间。"
	case answeredTool:
		content = "已收到操作结果。偏好候选请在记忆页确认，任务与日历进度可在任务页查看。"
	case strings.Contains(user, "记住") || strings.Contains(strings.ToLower(user), "remember"):
		arguments, _ := json.Marshal(map[string]string{"content": "先说要点，再展开细节。"})
		call = map[string]any{"id": "ui_" + uuid.NewString(), "type": "function", "function": map[string]string{"name": "suggest_preference", "arguments": string(arguments)}}
	case strings.Contains(user, "创建日程") || strings.Contains(strings.ToLower(user), "create calendar"):
		arguments, _ := json.Marshal(map[string]any{"title": "合成日历安排", "start_at_ms": time.Now().Add(48 * time.Hour).UnixMilli(), "end_at_ms": time.Now().Add(49 * time.Hour).UnixMilli()})
		call = map[string]any{"id": "ui_" + uuid.NewString(), "type": "function", "function": map[string]string{"name": "calendar_create", "arguments": string(arguments)}}
	case strings.Contains(user, "创建聊天提醒"):
		arguments, _ := json.Marshal(map[string]any{"instruction": "合成聊天提醒", "daily_steps": 8000, "time_zone": "Asia/Shanghai", "expires_at_ms": time.Now().Add(24 * time.Hour).UnixMilli()})
		call = map[string]any{"id": "ui_" + uuid.NewString(), "type": "function", "function": map[string]string{"name": "condition_reminder", "arguments": string(arguments)}}
	}
	finish := "stop"
	message := map[string]any{"content": content}
	delta := map[string]any{"content": content}
	if call != nil {
		finish = "tool_calls"
		message = map[string]any{"tool_calls": []any{call}}
		call["index"] = 0
		delta = map[string]any{"tool_calls": []any{call}}
	}
	usage := map[string]int{"prompt_tokens": 80, "completion_tokens": 50}
	if !request.Stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": message, "finish_reason": finish}}, "usage": usage})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	if strings.Contains(user, "慢一点") || strings.Contains(strings.ToLower(user), "slowly") {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(4 * time.Second):
		}
	}
	chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}, "usage": usage})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
}

func uiMatchedEvent(ctx context.Context, pool *pgxpool.Pool, owner, address string) error {
	var device string
	var seq int64
	err := pool.QueryRow(ctx, `SELECT d.id::text,d.listener_receipt_seq FROM devices d WHERE d.user_id=$1 AND d.active AND EXISTS
        (SELECT 1 FROM tasks t WHERE t.origin_device_id=d.id AND t.kind='event' AND t.intent_state='active' AND t.lifecycle_state='open')
        ORDER BY d.id DESC LIMIT 1`, owner).Scan(&device, &seq)
	if err != nil {
		return err
	}
	token := "dev_ui_fixture_" + uuid.NewString()
	_, err = pool.Exec(ctx, `INSERT INTO device_tokens(token_hash,device_id,expires_at) VALUES($1,$2,now()+interval '15 minutes')`, auth.Digest(token), device)
	if err != nil {
		return err
	}
	send := func(method, path string, body any) ([]byte, error) {
		var payload []byte
		if body != nil {
			payload, _ = json.Marshal(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, address+path, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		data, err := io.ReadAll(io.LimitReader(res.Body, 128<<10))
		if err != nil {
			return nil, err
		}
		if res.StatusCode >= 300 {
			return nil, fmt.Errorf("fixture device HTTP status %d", res.StatusCode)
		}
		return data, nil
	}
	raw, err := send("GET", "/v1/devices/"+device+"/listeners", nil)
	if err != nil {
		return err
	}
	var config struct {
		Revision int64               `json:"revision"`
		Upserts  []product.WatchSpec `json:"upserts"`
	}
	if err = json.Unmarshal(raw, &config); err != nil {
		return err
	}
	if len(config.Upserts) == 0 {
		return fmt.Errorf("no active synthetic watches")
	}
	results := make([]product.WatchResult, 0, len(config.Upserts))
	events := make([]product.DeviceEvent, 0, len(config.Upserts))
	now := time.Now()
	for _, watch := range config.Upserts {
		location, err := time.LoadLocation(watch.Rule.Window.Zone)
		if err != nil {
			return err
		}
		results = append(results, product.WatchResult{ID: watch.ID, State: "running"})
		events = append(events, product.DeviceEvent{ID: uuid.NewString(), Watch: watch.ID, Revision: config.Revision, At: now.UnixMilli(), Window: now.In(location).Format("2006-01-02"), Data: product.Object{"matched": true}})
	}
	if _, err = send("POST", "/v1/devices/"+device+"/listeners/receipts", product.ListenerReceipt{Seq: seq + 1, Revision: config.Revision, Results: results}); err != nil {
		return err
	}
	_, err = send("POST", "/v1/devices/"+device+"/events", events)
	return err
}
