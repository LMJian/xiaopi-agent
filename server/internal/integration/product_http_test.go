package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"personal-agent/server/internal/testutil"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"personal-agent/server/internal/app"
	"personal-agent/server/internal/product"
)

func TestMVPEventDeliveryHTTP(t *testing.T) {
	a, runtime, user := setup(t)
	var email string
	require(t, pool.QueryRow(ctx, "SELECT email FROM users WHERE id=$1", user.UserID).Scan(&email))
	login, err := testutil.SignIn(ctx, a.Pool, email)
	require(t, err)
	userToken := login["access_token"].(string)
	deviceID, deviceToken, _ := device(t, a, user)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require(t, err)
	address := listener.Addr().String()
	require(t, listener.Close())
	running, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- app.Serve(running, address, pool, key, testutil.Apple().Provider()) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			require(t, err)
		case <-time.After(8 * time.Second):
			t.Error("Hertz shutdown timed out")
		}
	}()
	client := &http.Client{Timeout: 2 * time.Second}
	base := "http://" + address
	readyDeadline := time.Now().Add(4 * time.Second)
	for {
		response, err := client.Get(base + "/readyz")
		if err == nil {
			response.Body.Close()
			if response.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(readyDeadline) {
			t.Fatal("MVP service not ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
	request := func(method, path, token string, in any, want int, out any) []byte {
		t.Helper()
		data, err := json.Marshal(in)
		require(t, err)
		req, err := http.NewRequest(method, base+path, bytes.NewReader(data))
		require(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		response, err := client.Do(req)
		require(t, err)
		defer response.Body.Close()
		result, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		require(t, err)
		if response.StatusCode != want {
			t.Fatalf("%s %s: HTTP %d, wanted %d, response %s", method, path, response.StatusCode, want, result)
		}
		if out != nil {
			require(t, json.Unmarshal(result, out))
		}
		return result
	}
	conversation := uuid.NewString()
	path := "/v1/conversations/" + conversation
	request("POST", "/v1/conversations", userToken, map[string]any{"client_conversation_id": conversation}, 201, nil)
	now := time.Now().UTC()
	var task product.Task
	request("POST", "/v1/tasks", userToken, map[string]any{
		"kind": "event", "goal_kind": "notify", "instruction": "synthetic delivery", "conversation_id": conversation,
		"origin_device_id": deviceID, "expires_at_ms": now.Add(time.Hour).UnixMilli(), "idempotency_key": uuid.NewString(),
		"rule": map[string]any{"op": "all", "window": map[string]any{"kind": "local_day", "time_zone": "UTC"},
			"conditions": []map[string]any{{"id": "steps", "kind": "health.daily_steps", "operator": "gte", "value": 1000}},
			"emit":       map[string]any{"kind": "once_per_window", "on_new_subscription": "recheck"}},
	}, 201, &task)
	devicePath := "/v1/devices/" + deviceID
	var config struct {
		Revision int64               `json:"revision"`
		Watches  []product.WatchSpec `json:"upserts"`
	}
	request("GET", devicePath+"/listeners", deviceToken, nil, 200, &config)
	if len(config.Watches) != 1 {
		t.Fatal("no listener configuration")
	}
	receipt := product.ListenerReceipt{Seq: 1, Revision: config.Revision,
		Results: []product.WatchResult{{ID: strings.ToUpper(config.Watches[0].ID), State: "running"}}}
	request("POST", devicePath+"/listeners/receipts", deviceToken, receipt, 200, nil)
	receipt.Results[0].ID = config.Watches[0].ID
	request("POST", devicePath+"/listeners/receipts", deviceToken, receipt, 200, nil)
	event := product.DeviceEvent{ID: uuid.NewString(), Watch: config.Watches[0].ID, Revision: config.Revision, At: now.UnixMilli(),
		Window: now.Format("2006-01-02"), Data: product.Object{"matched": true}}
	var ingestion []struct{ Status string }
	request("POST", devicePath+"/events", deviceToken, []product.DeviceEvent{event, event}, 202, &ingestion)
	if len(ingestion) != 2 || ingestion[0].Status != "accepted" || ingestion[1].Status != "duplicate" {
		t.Fatalf("event results: %#v", ingestion)
	}
	var snapshot struct{ Messages []product.Message }
	deadline := time.Now().Add(6 * time.Second)
	for {
		request("GET", path, userToken, nil, 200, &snapshot)
		if len(snapshot.Messages) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the received event did not produce a persisted message")
		}
		time.Sleep(50 * time.Millisecond)
	}
	msg := snapshot.Messages[0]
	if len(snapshot.Messages) != 1 || msg.Text != "提醒条件已满足：synthetic delivery" {
		t.Fatalf("unexpected message: %#v", msg)
	}
	var fetched product.Message
	request("GET", path+"/messages/"+msg.ID, userToken, nil, 200, &fetched)
	if msg.ID != fetched.ID || fetched.Text != msg.Text {
		t.Fatal("single-message catch-up differed from snapshot")
	}
	events := request("GET", path+"/events?after=0", userToken, nil, 200, nil)
	if !strings.Contains(string(events), "event: message_committed") || !strings.Contains(string(events), msg.ID) {
		t.Fatal("SSE did not replay the same message")
	}
	request("GET", "/v1/tasks/"+task.ID, userToken, nil, 200, &task)
	if task.Lifecycle != "completed" {
		t.Fatalf("notification task is %q", task.Lifecycle)
	}
	for _, query := range []string{"", "?status=ended", "?status=active", "?status=paused"} {
		var page struct{ Items []product.Task }
		request("GET", "/v1/tasks"+query, userToken, nil, 200, &page)
		found := false
		for _, item := range page.Items {
			found = found || item.ID == task.ID
		}
		if want := query == "" || query == "?status=ended"; found != want {
			t.Fatalf("task list %q: found completed task = %t, want %t", query, found, want)
		}
		if query == "?status=paused" && len(page.Items) != 0 {
			t.Fatalf("expected a successful empty paused page, got %d items", len(page.Items))
		}
	}
	request("GET", "/v1/tasks?status=unknown", userToken, nil, 422, nil)
	request("GET", "/v1/tasks?status=paused", deviceToken, nil, 401, nil)
	closed, stopRead := context.WithCancel(ctx)
	stopRead()
	page, err := product.New(pool, a, runtime, key).Tasks(closed, user, "", "paused")
	if !errors.Is(err, context.Canceled) || page != nil {
		t.Fatalf("canceled task query reported successful data: %v, %v", page, err)
	}
	observed := product.MessageReceipt{Message: msg.ID, Version: msg.Version, Stage: "displayed", Observed: time.Now().UnixMilli()}
	request("POST", devicePath+"/message-receipts", deviceToken, []product.MessageReceipt{observed}, 200, nil)
	request("GET", path, deviceToken, nil, 401, nil)
}
