package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"personal-agent/server/internal/testutil"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/checkpoint"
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
	owner, err := testutil.CreateAccount(ctx, account.Pool, os.Getenv("UI_APPLE_SUBJECT"))
	if err != nil {
		t.Fatal(err)
	}

	// Test-only fault selection, excluded from production migrations and builds.
	if _, err = pool.Exec(ctx, `CREATE TABLE ui_event_failure_target(task_id uuid PRIMARY KEY,armed_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}

	var interruptReply atomic.Bool
	model := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uiModelResponse(w, r, interruptReply.Load())
	}))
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
	go func() { done <- Serve(ctx, address, pool, key, testutil.Apple().Provider()) }()
	var offline atomic.Bool
	var blockMessages atomic.Bool
	var holdAccount atomic.Bool
	var heldAccounts atomic.Int64
	var cancelApple atomic.Bool
	var eventRetryProbe atomic.Bool
	var eventProbeAttempts atomic.Int64
	var eventProbeFirstID atomic.Value
	var eventProbeWatch atomic.Value
	var listenerProbeFloor atomic.Int64
	var eventProbeIDReused atomic.Bool
	upstream, _ := url.Parse(serviceURL)
	reverse := httputil.NewSingleHostReverseProxy(upstream)
	var holdExport atomic.Bool
	var heldExports atomic.Int64
	var taskDetailReads atomic.Int64
	var calendarResultsMode atomic.Value
	var lastHeldCalendarResult atomic.Value
	releaseExport := make(chan struct{})
	var releaseOnce sync.Once
	reverse.ModifyResponse = func(response *http.Response) error {
		if response.Request.Method == http.MethodGet && response.StatusCode == http.StatusOK {
			taskID, ok := strings.CutPrefix(response.Request.URL.Path, "/v1/tasks/")
			if ok && !strings.Contains(taskID, "/") {
				taskDetailReads.Add(1)
			}
		}
		if response.Request.URL.Path == "/v1/memories/export" && holdExport.Load() {
			heldExports.Add(1)
			select {
			case <-releaseExport:
			case <-response.Request.Context().Done():
			case <-time.After(18 * time.Second):
			}
		}
		return nil
	}

	clientServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if offline.Load() || (blockMessages.Load() && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/messages")) {
			http.Error(w, "synthetic network unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/v1/account" && holdAccount.Load() {
			heldAccounts.Add(1)
			for deadline := time.Now().Add(12 * time.Second); holdAccount.Load() && time.Now().Before(deadline); {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		}
		if r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/v1/devices/") && strings.HasSuffix(r.URL.Path, "/result") {
			switch calendarResultsMode.Load() {
			case "hold":
				lastHeldCalendarResult.Store(r.URL.Path)
				http.Error(w, "synthetic calendar result unavailable", http.StatusServiceUnavailable)
				return
			case "reject-latest":
				if r.URL.Path == lastHeldCalendarResult.Load() {
					http.Error(w, "synthetic calendar result conflict", http.StatusConflict)
					return
				}
			}
		}
		if eventRetryProbe.Load() && r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/v1/devices/") && strings.HasSuffix(r.URL.Path, "/events") {
			body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
			var events []product.DeviceEvent
			if err != nil || json.Unmarshal(body, &events) != nil || len(events) == 0 || len(events) > 32 {
				http.Error(w, "unexpected synthetic event batch", http.StatusBadRequest)
				return
			}
			watch, _ := eventProbeWatch.Load().(string)
			for _, event := range events {
				if !strings.EqualFold(event.Watch, watch) {
					continue
				}
				if eventProbeAttempts.Add(1) == 1 {
					eventProbeFirstID.Store(event.ID)
					http.Error(w, "synthetic temporary event failure", http.StatusServiceUnavailable)
					return
				}
				eventProbeIDReused.Store(eventProbeFirstID.Load() == event.ID)
				break
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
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
		case "/apple-authorize":
			if cancelApple.Load() {
				http.Error(w, "synthetic authorization cancelled", 409)
				return
			}
			if body["nonce"] == "" || body["subject"] == "" {
				http.Error(w, "missing synthetic authorization fields", 400)
				return
			}
			_ = json.NewEncoder(w).Encode(testutil.Apple().Grant(body["subject"], body["nonce"]))

		case "/long-conversation", "/paged-conversation":
			if err := seedConversationHistory(ctx, pool, key, owner, r.URL.Path == "/long-conversation"); err != nil {
				fail(err)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"seeded": true})
		case "/approval-pagination":
			tag, err := pool.Exec(ctx, `WITH source AS (
 SELECT o.*,a.id AS approval_id FROM approvals a JOIN tool_operations o ON o.id=a.operation_id
 WHERE a.user_id=$1 AND a.state='pending' AND o.arguments IS NOT NULL ORDER BY a.created_at DESC LIMIT 1
), moved AS (
 UPDATE approvals SET id='00000000-0000-4000-8000-000000000001' FROM source WHERE approvals.id=source.approval_id
), added AS (
 INSERT INTO tool_operations(id,user_id,run_id,device_id,registration_version,auth_epoch,action,arguments_digest,state,expires_at)
 SELECT ('eeeeeeee-eeee-4eee-8eee-'||lpad(n::text,12,'0'))::uuid,user_id,run_id,device_id,registration_version,auth_epoch,action,arguments_digest,'awaiting_approval',expires_at
 FROM source CROSS JOIN generate_series(1,32) n RETURNING id,user_id,expires_at
) INSERT INTO approvals(id,user_id,operation_id,state,expires_at)
 SELECT ('ffffffff-ffff-4fff-8fff-'||right(id::text,12))::uuid,user_id,id,'pending',expires_at FROM added`, owner)
			if err != nil {
				fail(err)
				return
			}
			if tag.RowsAffected() != 32 {
				fail(fmt.Errorf("expected one real approval and 32 synthetic page fillers"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"seeded": true})
		case "/approval-pagination-clear":
			_, err := pool.Exec(ctx, `WITH removed AS (
 DELETE FROM approvals WHERE user_id=$1 AND operation_id::text LIKE 'eeeeeeee-eeee-4eee-8eee-%'
) DELETE FROM tool_operations WHERE user_id=$1 AND id::text LIKE 'eeeeeeee-eeee-4eee-8eee-%'`, owner)
			if err != nil {
				fail(err)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"cleared": true})
		case "/export-hold":
			holdExport.Store(true)
			_ = json.NewEncoder(w).Encode(map[string]bool{"held": true})
		case "/export-release":
			holdExport.Store(false)
			releaseOnce.Do(func() { close(releaseExport) })
			_ = json.NewEncoder(w).Encode(map[string]bool{"released": true})
		case "/status":
			counts := map[string]int{}
			counts["task_detail_reads"] = int(taskDetailReads.Load())
			counts["held_accounts"] = int(heldAccounts.Load())
			counts["device_event_attempts"] = int(eventProbeAttempts.Load())
			counts["device_receipt_rebased"] = 0
			if floor := listenerProbeFloor.Load(); floor > 0 {
				var count int
				err := pool.QueryRow(ctx, `SELECT count(*) FROM devices WHERE user_id=$1 AND active AND listener_receipt_seq>$2`, owner, floor).Scan(&count)
				if err != nil {
					fail(err)
					return
				}
				counts["device_receipt_rebased"] = count
			}
			if eventProbeIDReused.Load() {
				counts["device_event_same_id"] = 1
			} else {
				counts["device_event_same_id"] = 0
			}
			for key, query := range map[string]string{
				"active_apple_identities":     `SELECT count(*) FROM apple_identities WHERE user_id=$1 AND state='active'`,
				"retried_reminders":           `SELECT count(*) FROM tasks t JOIN task_occurrences o ON o.task_id=t.id JOIN prepared_outputs p ON p.run_id=o.run_id WHERE t.user_id=$1 AND t.kind='event' AND o.state='succeeded' AND p.state='committed' AND EXISTS(SELECT 1 FROM runs r WHERE r.user_id=t.user_id AND r.aggregate_key='task:'||t.id::text AND r.state='failed')`,
				"independent_event_completed": `SELECT count(*) FROM tasks t WHERE t.user_id=$1 AND t.kind='event' AND t.lifecycle_state='completed' AND t.review_ready_at>=(SELECT min(armed_at) FROM ui_event_failure_target) AND t.id NOT IN (SELECT task_id FROM ui_event_failure_target)`,
				"failed_reminders":            `SELECT count(*) FROM task_occurrences o JOIN tasks t ON t.id=o.task_id WHERE t.user_id=$1 AND t.kind='event' AND o.state='failed' AND t.active_run_id IS NULL AND o.deadline>now()`,
				"displayed_event_messages":    `SELECT count(DISTINCT m.id) FROM message_receipts mr JOIN messages m ON m.id=mr.message_id JOIN runs r ON r.id=m.source_run_id WHERE mr.user_id=$1 AND mr.stage='displayed' AND r.profile='event-v1'`,
				"review_ready_tasks":          `SELECT count(*) FROM tasks WHERE user_id=$1 AND review_ready_at IS NOT NULL`,
				"assistant_messages":          `SELECT count(*) FROM messages WHERE user_id=$1 AND role='assistant' AND body IS NOT NULL`,
				"user_messages":               `SELECT count(*) FROM messages WHERE user_id=$1 AND role='user'`,
				"precise_limits_preserved":    `SELECT count(*) FROM tasks WHERE user_id=$1 AND kind='event' AND version>1 AND max_delay_ms=119999 AND mod(extract(milliseconds FROM expires_at)::integer,1000)=123`,
				"completed_tasks":             `SELECT count(*) FROM tasks WHERE user_id=$1 AND lifecycle_state='completed'`,
				"active_users":                `SELECT count(*) FROM users WHERE id=$1 AND active`,
				"conversations":               `SELECT count(*) FROM conversations WHERE user_id=$1`,
				"running_main":                `SELECT count(*) FROM runs WHERE user_id=$1 AND profile='main' AND state='running'`,
				"latest_main_canceled":        `SELECT count(*) FROM (SELECT state FROM runs WHERE user_id=$1 AND profile='main' ORDER BY created_at DESC,id DESC LIMIT 1) latest WHERE state='canceled'`,
				"canceled_runs":               `SELECT count(*) FROM runs WHERE user_id=$1 AND state='canceled'`,
				"active_memories":             `SELECT count(*) FROM memories WHERE user_id=$1 AND status='active'`,
				"published_suggestions":       `SELECT count(*) FROM candidates c JOIN tasks t ON t.id=c.task_id WHERE c.user_id=$1 AND c.state='published' AND t.topic_key='task-review'`,
				"pending_approvals":           `SELECT count(*) FROM approvals WHERE user_id=$1 AND state='pending'`,
				"ready_calendar":              `SELECT count(*) FROM tool_operations WHERE user_id=$1 AND action='calendar.create' AND state='ready'`,
				"calendar_unknown":            `SELECT count(*) FROM tool_operations WHERE user_id=$1 AND action='calendar.create' AND state='unknown'`,
				"calendar_tasks":              `SELECT count(*) FROM tasks WHERE user_id=$1 AND goal_kind='action'`,
				"continued_tasks":             `SELECT count(*) FROM tasks t WHERE t.user_id=$1 AND (SELECT count(*) FROM task_occurrences oc WHERE oc.task_id=t.id)>1`,
				"extended_calendar_deadlines": `SELECT count(*) FROM tasks t JOIN tool_operations o ON o.id=t.creation_operation_id JOIN runs r ON r.id=o.run_id WHERE t.user_id=$1 AND t.goal_kind='action' AND o.action='calendar.create' AND t.expires_at>r.deadline`,
				"timed_reminders":             `SELECT count(*) FROM tasks WHERE user_id=$1 AND kind='scheduled'`,
				"timed_reminder_results": `SELECT count(*) FROM task_occurrences o JOIN tasks t ON t.id=o.task_id
				  JOIN prepared_outputs p ON p.run_id=o.run_id WHERE t.user_id=$1 AND t.kind='scheduled' AND p.state='committed'`,
				"health_reminder_results": `SELECT count(*) FROM task_occurrences o JOIN subscriptions s ON s.task_id=o.task_id
				  JOIN watches w ON w.id=s.watch_id JOIN prepared_outputs p ON p.run_id=o.run_id
				  WHERE o.user_id=$1 AND w.rule->'emit'->>'on_new_subscription'='future_only'
				    AND w.rule->'conditions'->0->>'kind' LIKE 'health.%' AND p.state='committed'`,
				"departure_results": `SELECT count(*) FROM task_occurrences o JOIN subscriptions s ON s.task_id=o.task_id
				  JOIN watches w ON w.id=s.watch_id JOIN prepared_outputs p ON p.run_id=o.run_id
				  WHERE o.user_id=$1 AND w.rule->'conditions'->0->>'kind'='location.exited' AND p.state='committed'`,
				"departure_events": `SELECT count(*) FROM events e JOIN watches w ON w.id=e.watch_id
				  WHERE e.user_id=$1 AND w.rule->'conditions'->0->>'kind'='location.exited'`,
				"goal_manual_marks": `SELECT count(*) FROM goal_progress_entries WHERE user_id=$1 AND source='manual'`,
				"goal_linked_tasks": `SELECT count(*) FROM goal_progress_tasks WHERE user_id=$1`,
				"calendar_success":  `SELECT count(*) FROM tool_operations WHERE user_id=$1 AND action='calendar.create' AND state='succeeded'`,
			} {
				var n int
				if err := pool.QueryRow(ctx, query, owner).Scan(&n); err != nil {
					fail(err)
					return
				}
				counts[key] = n
			}
			counts["held_exports"] = int(heldExports.Load())
			_ = json.NewEncoder(w).Encode(counts)
		case "/task-status-pagination", "/task-status-pagination-clear":
			const conversation = "90000000-0000-4000-8000-000000000000"
			var err error
			if r.URL.Path == "/task-status-pagination" {
				_, err = pool.Exec(ctx, `WITH page_conversation AS (
                    INSERT INTO conversations(id,user_id) VALUES($2,$1) RETURNING id
                  ) INSERT INTO tasks (id,user_id,conversation_id,creation_operation_id,kind,goal_kind,intent_state,expires_at,created_at)
                  SELECT ('90000000-0000-4000-8000-'||lpad(n::text,12,'0'))::uuid,$1,c.id,gen_random_uuid(),
                    'event','notify',CASE WHEN n=1 THEN 'paused' ELSE 'active' END,now()+interval '1 day',
                    CASE WHEN n=1 THEN now()-interval '2 days' ELSE now() END
                  FROM page_conversation c CROSS JOIN generate_series(1,34) n`, owner, conversation)
			} else {
				_, err = pool.Exec(ctx, `WITH removed AS (DELETE FROM tasks WHERE user_id=$1 AND conversation_id=$2)
                  DELETE FROM conversations WHERE user_id=$1 AND id=$2`, owner, conversation)
			}
			if err != nil {
				fail(err)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"updated": true})
		case "/goal-due":
			// Advance the isolated fixture window only. Production never rewrites
			// its frozen UTC calendar boundaries.
			if body["facts"] == "include" {
				if _, err := pool.Exec(ctx, `UPDATE tasks SET review_ready_at=now()-interval '2 days' WHERE user_id=$1 AND review_ready_at IS NOT NULL`, owner); err != nil {
					fail(err)
					return
				}
			}
			_, err := pool.Exec(ctx, `UPDATE goal_review_windows SET starts_at=now()-interval '8 days',ends_at=now()-interval '1 day',due_at=now()-interval '1 hour',deadline=now()+interval '47 hours' WHERE user_id=$1 AND week_no=(SELECT min(week_no) FROM goal_review_windows WHERE user_id=$1 AND state='scheduled') AND state='scheduled'`, owner)
			if err != nil {
				fail(err)
				return
			}

			time.Sleep(6 * time.Second)
			_ = json.NewEncoder(w).Encode(map[string]bool{"advanced": true})
		case "/source-tombstone":
			_, err := pool.Exec(ctx, `UPDATE messages SET body=NULL WHERE user_id=$1 AND id IN (SELECT source_message_id FROM memories WHERE user_id=$1 AND status='active')`, owner)
			if err != nil {
				fail(err)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"cleared": true})
		case "/task-version-bump":
			tag, err := pool.Exec(ctx, `UPDATE tasks SET version=version+1 WHERE id=(SELECT t.id FROM tasks t JOIN tool_operations o ON o.id=t.creation_operation_id WHERE t.user_id=$1 AND t.goal_kind='action' AND o.state='awaiting_approval' ORDER BY t.created_at DESC,t.id DESC LIMIT 1)`, owner)
			if err != nil {
				fail(err)
				return
			}
			if tag.RowsAffected() != 1 {
				fail(fmt.Errorf("expected one pending synthetic calendar task"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"changed": true})
		case "/precise-task-limits":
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
			_ = json.NewEncoder(w).Encode(map[string]bool{"loaded_precise_values": true})
		case "/scheduled-reminder-due":
			delaySeconds := 125
			if body["subsequent"] == "true" {
				delaySeconds = 2
			}
			tag, err := pool.Exec(ctx, `UPDATE task_schedules q SET
			  first_fire_at=now()-make_interval(secs=>$2),next_fire_at=now()-make_interval(secs=>$2)
			  WHERE q.task_id=(SELECT id FROM tasks WHERE user_id=$1 AND kind='scheduled' AND lifecycle_state='open'
			  AND intent_state='active' ORDER BY created_at DESC,id DESC LIMIT 1)`, owner, float64(delaySeconds))
			if err != nil {
				fail(err)
				return
			}
			if tag.RowsAffected() != 1 {
				fail(fmt.Errorf("expected one active timed reminder"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"scheduled": true})
		case "/goal-current-week":
			tag, err := pool.Exec(ctx, `UPDATE goal_review_windows w SET starts_at=now()-interval '1 hour' FROM goals g
			  WHERE g.user_id=$1 AND g.state='active' AND g.id=w.goal_id AND w.week_no=1 AND w.ends_at>now()`, owner)
			if err != nil {
				fail(err)
				return
			}
			if tag.RowsAffected() != 1 {
				fail(fmt.Errorf("expected one active goal"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"started": true})
		case "/topic-due":
			_, err := pool.Exec(ctx, `UPDATE topic_settings SET next_due=now()-interval '1 second' WHERE user_id=$1`, owner)
			if err != nil {
				fail(err)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"scheduled": true})
		case "/apple-authorization-mode":
			cancelApple.Store(body["state"] == "cancel")
			_ = json.NewEncoder(w).Encode(map[string]bool{"accepted": true})
		case "/network":
			offline.Store(body["state"] == "offline")
			blockMessages.Store(body["state"] == "block-messages")
			holdAccount.Store(body["state"] == "hold-account")
			_ = json.NewEncoder(w).Encode(map[string]bool{"offline": offline.Load()})
		case "/reply-mode":
			interruptReply.Store(body["state"] == "interrupted")
			_ = json.NewEncoder(w).Encode(map[string]bool{"updated": true})
		case "/device-event-retry":
			eventRetryProbe.Store(false)
			eventProbeAttempts.Store(0)
			eventProbeIDReused.Store(false)
			listenerProbeFloor.Store(0)
			if body["state"] == "enabled" {
				var watch string
				err := pool.QueryRow(ctx, `SELECT sub.watch_id::text FROM subscriptions sub JOIN tasks t ON t.id=sub.task_id
 WHERE t.user_id=$1 AND t.kind='event' AND t.intent_state='active' AND t.lifecycle_state='open'
 ORDER BY t.created_at DESC,t.id DESC LIMIT 1`, owner).Scan(&watch)
				if err != nil {
					fail(err)
					return
				}
				eventProbeWatch.Store(watch)
				var floor int64
				err = pool.QueryRow(ctx, `UPDATE devices d SET listener_receipt_seq=d.listener_receipt_seq+5,listener_receipt_digest=NULL
 FROM watches w WHERE d.id=w.device_id AND d.user_id=$1 AND d.active AND w.id=$2 RETURNING d.listener_receipt_seq`, owner, watch).Scan(&floor)
				if err != nil {
					fail(err)
					return
				}
				listenerProbeFloor.Store(floor)
				eventRetryProbe.Store(true)
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"updated": true})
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
		case "/calendar-result-mode":
			switch mode := body["state"]; mode {
			case "hold", "reject-latest", "pass":
				calendarResultsMode.Store(mode)
			default:
				http.Error(w, "unknown calendar result mode", http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"updated": true})
		case "/calendar-resolution-version-bump":
			tag, err := pool.Exec(ctx, `UPDATE tool_operations SET version=version+1
                WHERE user_id=$1 AND action='calendar.create' AND state='unknown'`, owner)
			if err != nil {
				fail(err)
				return
			}
			if tag.RowsAffected() != 1 {
				fail(fmt.Errorf("expected one calendar operation awaiting reconciliation"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"changed": true})
		case "/fail-next-reminder":
			// The sequence increment survives the injected transaction rollback,
			// so only the first real event computation fails. UI retries use the
			// production retry endpoint and original occurrence deadline.
			_, err := pool.Exec(ctx, `CREATE SEQUENCE ui_event_failure;
              CREATE FUNCTION ui_event_failure() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
                IF EXISTS(SELECT 1 FROM task_occurrences o JOIN ui_event_failure_target target ON target.task_id=o.task_id WHERE o.run_id=NEW.run_id) THEN
                  IF nextval('ui_event_failure')=1 THEN RAISE EXCEPTION 'synthetic event calculation failure'; END IF;
                END IF;
                RETURN NEW;
              END $$;
              CREATE TRIGGER ui_event_failure BEFORE INSERT ON prepared_outputs FOR EACH ROW EXECUTE FUNCTION ui_event_failure()`)
			if err != nil {
				fail(err)
				return
			}
			selected, err := pool.Exec(ctx, `INSERT INTO ui_event_failure_target(task_id) SELECT id FROM tasks
				WHERE user_id=$1 AND id=$2 AND kind='event' AND lifecycle_state='open'`, owner, body["task_id"])
			if err != nil {
				fail(err)
				return
			}
			if selected.RowsAffected() != 1 {
				fail(fmt.Errorf("expected one target reminder"))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]bool{"armed": true})
		case "/matched-event":
			if err := uiMatchedEvent(ctx, pool, owner, serviceURL, body["task_id"]); err != nil {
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

func seedConversationHistory(ctx context.Context, pool *pgxpool.Pool, key []byte, owner string, longRows bool) error {
	count, title := 36, "分段会话回归"
	if longRows {
		count, title = 4097, "长会话回归"
	}
	conversation := uuid.NewString()
	codec, err := checkpoint.New(pool, key, owner, conversation)
	if err != nil {
		return err
	}
	batch := &pgx.Batch{}
	batch.Queue(`INSERT INTO conversations(id,user_id,event_seq) VALUES($1,$2,$3)`, conversation, owner, count)
	long := strings.Repeat("步", 8192)
	for seq := 1; seq <= count; seq++ {
		message := uuid.NewString()
		text := "合成历史"
		switch {
		case seq == 1:
			text = title
		case seq == count:
			text = "长历史最后一条"
		case longRows && seq > count-33:
			text = long
		}
		body, err := codec.Encode("message:"+message, []byte(text))
		if err != nil {
			return err
		}
		batch.Queue(`INSERT INTO messages(id,user_id,conversation_id,role,seq,body) VALUES($1,$2,$3,'user',$4,$5)`,
			message, owner, conversation, seq, body)
	}
	return pool.SendBatch(ctx, batch).Close()
}

func uiModelResponse(w http.ResponseWriter, r *http.Request, interruptReply bool) {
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
	quotedReview := false
	if len(request.Messages) > 0 {
		system = request.Messages[0].Content
	}
	for _, message := range request.Messages {
		if message.Role == "user" && strings.HasPrefix(message.Content, "Quoted suggestion for reference only") && strings.Contains(message.Content, "结合已确认偏好") {
			quotedReview = true
		}
		if message.Role == "user" && !strings.HasPrefix(message.Content, "Reference data") {
			user = message.Content
		}
	}
	answeredTool := len(request.Messages) > 0 && request.Messages[len(request.Messages)-1].Role == "tool"
	content := "## 从轻松的安排开始\n先说三点，再展开细节。\n- 选择一个容易坚持的时间。\n- 从十分钟开始。\n- 完成后再调整下一步。"
	var call map[string]any
	switch {
	case strings.Contains(system, "read-only conversation digest"):
		content = "本次整理完成，已列出合成阅读计划。"
		if strings.Contains(user, "仅列书名") {
			content = "补充整理完成，保留三本书名。"
		}
	case strings.Contains(system, "read-only Main Agent review"):
		content = "SEND"
	case strings.Contains(system, "single short"):
		content = "结合已确认偏好，可以把下一步安排放进一个容易记住的时间。"
	case quotedReview && user == "Continue this suggestion":
		content = "已根据引用的建议继续安排。"
	case answeredTool:
		content = "已收到操作结果。偏好候选请在记忆页确认，任务与日历进度可在任务页查看。"
	case strings.Contains(user, "记住") || strings.Contains(strings.ToLower(user), "remember"):
		arguments, _ := json.Marshal(map[string]string{"content": "先说要点，再展开细节。"})
		call = map[string]any{"id": "ui_" + uuid.NewString(), "type": "function", "function": map[string]string{"name": "suggest_preference", "arguments": string(arguments)}}
	case strings.Contains(user, "创建日程") || strings.Contains(strings.ToLower(user), "create calendar"):
		arguments, _ := json.Marshal(map[string]any{"mode": "new", "title": "合成日历安排"})
		call = map[string]any{"id": "ui_" + uuid.NewString(), "type": "function", "function": map[string]string{"name": "calendar_create", "arguments": string(arguments)}}
	case strings.Contains(user, "补充时区"):
		call = map[string]any{"id": "ui_" + uuid.NewString(), "type": "function", "function": map[string]string{"name": "calendar_create", "arguments": `{"mode":"continue","time_zone":"Asia/Shanghai"}`}}
	case strings.Contains(user, "创建聊天提醒"):
		arguments, _ := json.Marshal(map[string]any{"instruction": "合成聊天提醒", "daily_steps": 8000, "time_zone": "Asia/Shanghai", "expires_at_ms": time.Now().Add(24 * time.Hour).UnixMilli()})
		call = map[string]any{"id": "ui_" + uuid.NewString(), "type": "function", "function": map[string]string{"name": "condition_reminder", "arguments": string(arguments)}}
	}
	finish := "stop"
	if interruptReply && strings.Contains(user, "恢复回复的合成请求") {
		finish = "length"
	}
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
		case <-time.After(20 * time.Second):
		}
	}
	chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}, "usage": usage})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
}

func uiMatchedEvent(ctx context.Context, pool *pgxpool.Pool, owner, address, taskID string) error {
	var device, watchID string
	// Let the simulator install the rule with its normal receipt before injecting a sample.
	// A second receipt writer on behalf of the same device would race its outbox sequence.
	readyCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()
	var err error
	for {
		err = pool.QueryRow(readyCtx, `SELECT d.id::text, w.id::text FROM tasks t
		  JOIN subscriptions sub ON sub.task_id=t.id JOIN watches w ON w.id=sub.watch_id
		  JOIN devices d ON d.id=w.device_id AND d.id=t.origin_device_id
		  WHERE t.user_id=$1 AND t.id=$2 AND t.kind='event' AND t.intent_state='active'
		    AND t.lifecycle_state='open' AND t.expires_at>now()
		    AND d.active AND sub.state='active' AND w.active AND w.state='running'`, owner, taskID).Scan(&device, &watchID)
		if err == nil {
			break
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		select {
		case <-readyCtx.Done():
			return fmt.Errorf("fixture waits for the simulator to confirm the active listener: %w", readyCtx.Err())
		case <-ticker.C:
		}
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
	index := slices.IndexFunc(config.Upserts, func(watch product.WatchSpec) bool { return watch.ID == watchID })
	if index < 0 {
		return fmt.Errorf("listener for fixture task %s is missing from the device snapshot", taskID)
	}
	rule := config.Upserts[index].Rule
	location, err := time.LoadLocation(rule.Window.Zone)
	if err != nil {
		return err
	}
	now := time.Now()
	window := now.In(location).Format("2006-01-02")
	if rule.Window.Kind == "completion" {
		window = uuid.NewString()
	}
	event := product.DeviceEvent{ID: uuid.NewString(), Watch: watchID, Revision: config.Revision, At: now.UnixMilli(), Window: window, Data: product.Object{"matched": true}}
	raw, err = send("POST", "/v1/devices/"+device+"/events", []product.DeviceEvent{event})
	if err != nil {
		return err
	}
	var receipts []struct {
		Status  string `json:"status"`
		Matched int    `json:"matched_subscriptions"`
	}
	if err = json.Unmarshal(raw, &receipts); err != nil {
		return err
	}
	if len(receipts) != 1 {
		return fmt.Errorf("fixture expected one event receipt, got %d", len(receipts))
	}
	if receipt := receipts[0]; receipt.Status != "accepted" || receipt.Matched < 1 {
		return fmt.Errorf("fixture event for task %s did not match an active subscription: %+v", taskID, receipt)
	}
	return nil
}
