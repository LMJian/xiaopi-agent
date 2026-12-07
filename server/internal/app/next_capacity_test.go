package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"personal-agent/server/internal/testutil"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/network/standard"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/jobs"
	"personal-agent/server/internal/product"
)

type capacityTrace struct {
	sync.Mutex
	times map[string]map[string]time.Time
}

func (h *capacityTrace) Enabled(context.Context, slog.Level) bool { return true }
func (h *capacityTrace) Handle(_ context.Context, r slog.Record) error {
	var run string
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "run_id" {
			run = a.Value.String()
		}
		return true
	})
	if run != "" {
		h.Lock()
		if h.times[run] == nil {
			h.times[run] = map[string]time.Time{}
		}
		if _, exists := h.times[run][r.Message]; !exists {
			h.times[run][r.Message] = time.Now()
		}
		h.Unlock()
	}
	return nil
}
func (h *capacityTrace) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *capacityTrace) WithGroup(string) slog.Handler      { return h }
func (h *capacityTrace) sample(run string) (float64, float64, bool) {
	h.Lock()
	defer h.Unlock()
	m := h.times[run]
	queued, claimed, draft := m["run_queued"], m["job_claimed"], m["draft_first_committed"]
	return float64(claimed.Sub(queued).Microseconds()) / 1000, float64(draft.Sub(queued).Microseconds()) / 1000,
		!queued.IsZero() && !claimed.IsZero() && !draft.IsZero()
}

// The background profile is a controlled two-second model using the production
// budget, lease and Worker paths. Foreground traffic uses the real Hertz routes,
// Main, model HTTP adapter, streaming drafts and publication transactions.
type capacityModel struct{}

func (capacityModel) Generate(ctx context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(2 * time.Second):
	}
	m := schema.AssistantMessage("synthetic background result", nil)
	m.ResponseMeta = &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 10, CompletionTokens: 10, TotalTokens: 20}}
	return m, nil
}
func (m capacityModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	r, err := m.Generate(ctx, input, opts...)
	if err != nil {
		return nil, err
	}
	return schema.StreamReaderFromArray([]*schema.Message{r}), nil
}

func capacityP95(values []float64) float64 {
	ordered := append([]float64(nil), values...)
	sort.Float64s(ordered)
	return ordered[int(math.Ceil(float64(len(ordered))*.95))-1]
}

func TestNextCapacity(t *testing.T) {
	if os.Getenv("NEXT_CAPACITY") != "1" {
		t.Skip("isolated capacity runner only")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err = pool.Exec(ctx, "TRUNCATE users,checkpoints CASCADE"); err != nil {
		t.Fatal(err)
	}
	trace := &capacityTrace{times: map[string]map[string]time.Time{}}
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(trace))
	defer slog.SetDefault(previousLogger)
	modelServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"合成容量回复\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":10}}\n\ndata: [DONE]\n\n")
	}))
	defer modelServer.Close()
	roots := x509.NewCertPool()
	roots.AddCert(modelServer.Certificate())
	previousTransport := http.DefaultTransport
	transport := previousTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "api.deepseek.com:443" {
			return nil, fmt.Errorf("unexpected synthetic model destination")
		}
		dialer := tls.Dialer{Config: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12}}
		return dialer.DialContext(ctx, network, strings.TrimPrefix(modelServer.URL, "https://"))
	}
	http.DefaultTransport = transport
	defer func() { http.DefaultTransport = previousTransport; transport.CloseIdleConnections() }()
	for k, v := range map[string]string{"DEEPSEEK_API_KEY": "synthetic-capacity-key", "MODEL_NAME": "deepseek-flash", "MODEL_INPUT_MICRO_USD_PER_MTOK": "1000", "MODEL_OUTPUT_MICRO_USD_PER_MTOK": "1000", "MODEL_RUN_BUDGET_MICRO_USD": "100000"} {
		t.Setenv(k, v)
	}
	key := []byte("01234567890123456789012345678901")
	a := auth.New(pool)
	rt := agent.New(pool, a, key)
	business := product.New(pool, a, rt, key)
	workers := &jobs.Workers{Backend: rt, Handlers: map[string]jobs.Handler{
		"run/main": business.Main, "run/weekly-review-v1": business.GoalReview, "publish": business.Publish,
		"run/capacity-background": func(ctx context.Context, l jobs.Lease) ([]byte, error) {
			model := &agent.BudgetedModel{Runtime: rt, Lease: l, Inner: capacityModel{}, Pricing: agent.Pricing{Version: l.Profile, InputRate: 1000, OutputRate: 1000, MaxOutput: 20}, ModelID: "capacity-fixture"}
			_, err := model.Generate(ctx, []*schema.Message{schema.UserMessage("synthetic background evidence")})
			if err == nil {
				jobs.Observe(ctx, "capacity_background_finished")
			}
			return nil, err
		},
	}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	h := server.New(server.WithHostPorts(address), server.WithTransport(standard.NewTransporter))
	identityRoutes(h, a, rt, workers, business.CancelRun)
	apple, err := auth.NewAppleService(a, key, testutil.Apple().Provider())
	if err != nil {
		t.Fatal(err)
	}
	appleRoutes(h, a, apple, workers)
	productRoutes(h, a, business)
	done := make(chan error, 1)
	go func() { done <- h.Run() }()
	defer func() {
		stop, cleanup := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanup()
		h.Shutdown(stop)
		<-done
	}()
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{Proxy: nil}}
	base := "http://" + address
	request := func(method, path, token string, in, out any) {
		t.Helper()
		var data []byte
		if in != nil {
			data, _ = json.Marshal(in)
		}
		req, e := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(data))
		if e != nil {
			t.Fatal(e)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, e := client.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		if res.StatusCode >= 300 {
			body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
			t.Fatalf("%s %s HTTP %d: %s", method, path, res.StatusCode, body)
		}
		if out != nil {
			if e = json.NewDecoder(res.Body).Decode(out); e != nil {
				t.Fatal(e)
			}
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, e := net.DialTimeout("tcp", address, 50*time.Millisecond)
		if e == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Hertz readiness")
		}
		time.Sleep(10 * time.Millisecond)
	}
	var users []auth.Principal
	var tokens, conversations []string
	for i := 0; i < 2; i++ {
		email := fmt.Sprintf("capacity-%d@example.invalid", i)
		var challenge auth.AppleChallenge
		request("POST", "/v1/auth/apple/challenges", "", nil, &challenge)
		authorization := testutil.Apple().Grant(email, challenge.Nonce)
		authorization.ChallengeToken = challenge.ChallengeToken
		var login map[string]any
		request("POST", "/v1/auth/apple/sessions", "", authorization, &login)
		token := login["access_token"].(string)
		u, e := a.Authenticate(ctx, token)
		if e != nil {
			t.Fatal(e)
		}
		cid := uuid.NewString()
		request("POST", "/v1/conversations", token, map[string]string{"client_conversation_id": cid}, nil)
		users = append(users, u)
		tokens = append(tokens, token)
		conversations = append(conversations, cid)
	}
	stopWorkers := workers.Start(ctx)
	defer func() { cancel(); stopWorkers() }()
	waitFor := func(fn func() bool) {
		t.Helper()
		end := time.Now().Add(15 * time.Second)
		for !fn() {
			if time.Now().After(end) {
				t.Fatal("bounded capacity observation deadline")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	samples := func(count int) ([]float64, []float64) {
		queue, draft := []float64{}, []float64{}
		for i := 0; i < count; i++ {
			u := i % 2
			var accepted product.Accepted
			request("POST", "/v1/conversations/"+conversations[u]+"/messages", tokens[u], map[string]string{"client_message_id": uuid.NewString(), "content": fmt.Sprintf("合成容量样本 %d", i)}, &accepted)
			waitFor(func() bool {
				var n int
				err = pool.QueryRow(ctx, "SELECT count(*) FROM messages WHERE source_run_id=$1 AND role='assistant'", accepted.RunID).Scan(&n)
				return err == nil && n == 1
			})
			q, d, ok := trace.sample(accepted.RunID)
			if !ok {
				t.Fatal("missing committed draft/claim observations")
			}
			queue = append(queue, q)
			draft = append(draft, d)
		}
		return queue, draft
	}
	// Warm-up is excluded from both fixed thirty-sample datasets.
	samples(1)
	idleQueue, idleDraft := samples(30)
	pumpCtx, stopPump := context.WithCancel(ctx)
	pumpDone := make(chan struct{})
	go func() {
		defer close(pumpDone)
		index := 0
		ticker := time.NewTicker(15 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-pumpCtx.Done():
				return
			case <-ticker.C:
			}
			var n int
			if e := pool.QueryRow(pumpCtx, "SELECT count(*) FROM runs WHERE profile='capacity-background' AND state NOT IN ('succeeded','failed','canceled')").Scan(&n); e != nil {
				return
			}
			if n < 4 {
				_, e := rt.Create(pumpCtx, users[index%2], agent.Spec{Aggregate: "capacity:" + uuid.NewString(), Profile: "capacity-background", Deadline: time.Now().Add(5 * time.Minute), MaxSteps: 1, MaxCost: 1000})
				if e != nil {
					return
				}
				index++
			}
		}
	}()
	defer func() { stopPump(); <-pumpDone }()
	waitFor(func() bool {
		var n int
		err = pool.QueryRow(ctx, "SELECT count(*) FROM jobs j JOIN runs r ON r.id=j.run_id WHERE r.profile='capacity-background' AND j.state='leased' AND j.lease_until>now()").Scan(&n)
		minimum := 1
		return err == nil && n >= minimum
	})
	loadedQueue, loadedDraft := samples(30)
	// Control requests must remain responsive while the background queue is full.
	cancelSamples, approvalSamples := []float64{}, []float64{}
	for i := 0; i < 30; i++ {
		u := users[i%2]
		run, e := rt.Create(ctx, u, agent.Spec{Aggregate: "control:" + uuid.NewString(), Profile: "capacity-control", Deadline: time.Now().Add(5 * time.Minute), MaxSteps: 1, MaxCost: 1000})
		if e != nil {
			t.Fatal(e)
		}
		// This synthetic Run waits for a user action. It is never a model job.
		if _, e = pool.Exec(ctx, "UPDATE jobs SET available_at=now()+interval '1 hour' WHERE run_id=$1", run); e != nil {
			t.Fatal(e)
		}
		start := time.Now()
		request("POST", "/v1/runs/"+run+"/cancel", tokens[i%2], map[string]int{"expected_version": 1}, nil)
		cancelSamples = append(cancelSamples, float64(time.Since(start).Microseconds())/1000)
		run, e = rt.Create(ctx, u, agent.Spec{Aggregate: "approval:" + uuid.NewString(), Profile: "capacity-control", Deadline: time.Now().Add(5 * time.Minute), MaxSteps: 1, MaxCost: 1000})
		if e != nil {
			t.Fatal(e)
		}
		if _, e = pool.Exec(ctx, "UPDATE jobs SET available_at=now()+interval '1 hour' WHERE run_id=$1", run); e != nil {
			t.Fatal(e)
		}
		device, wait, operation, approval := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
		if _, e = pool.Exec(ctx, `INSERT INTO devices(id,user_id,installation_id,public_key,created_session) VALUES($1,$2,$1,$3,$4)`, device, u.UserID, make([]byte, 32), u.TokenHash); e != nil {
			t.Fatal(e)
		}
		if _, e = pool.Exec(ctx, `INSERT INTO run_waits(id,user_id,run_id,step_key,state,wait_kind) VALUES($1,$2,$3,'capacity','preparing','approval')`, wait, u.UserID, run); e != nil {
			t.Fatal(e)
		}
		if _, e = pool.Exec(ctx, `INSERT INTO tool_operations(id,user_id,run_id,wait_id,device_id,registration_version,auth_epoch,action,arguments_digest,state,expires_at) VALUES($1,$2,$3,$4,$5,1,1,'calendar.create','synthetic','awaiting_approval',now()+interval '5 minutes')`, operation, u.UserID, run, wait, device); e != nil {
			t.Fatal(e)
		}
		if _, e = pool.Exec(ctx, `INSERT INTO approvals(id,user_id,operation_id,state,expires_at) VALUES($1,$2,$3,'pending',now()+interval '5 minutes')`, approval, u.UserID, operation); e != nil {
			t.Fatal(e)
		}
		start = time.Now()
		request("POST", "/v1/approvals/"+approval+"/decision", tokens[i%2], product.Decision{Version: 1, Choice: "deny", Key: uuid.NewString()}, nil)
		approvalSamples = append(approvalSamples, float64(time.Since(start).Microseconds())/1000)
		request("POST", "/v1/runs/"+run+"/cancel", tokens[i%2], map[string]int{"expected_version": 1}, nil)
	}
	trace.Lock()
	var backgroundFinished []time.Time
	for _, events := range trace.times {
		if finished, ok := events["capacity_background_finished"]; ok {
			backgroundFinished = append(backgroundFinished, finished)
		}
	}
	trace.Unlock()
	sort.Slice(backgroundFinished, func(i, j int) bool { return backgroundFinished[i].Before(backgroundFinished[j]) })
	var backgroundIntervals []float64
	for i := 1; i < len(backgroundFinished); i++ {
		backgroundIntervals = append(backgroundIntervals, float64(backgroundFinished[i].Sub(backgroundFinished[i-1]).Microseconds())/1000)
	}
	if len(backgroundIntervals) < 2 {
		t.Fatal("background did not make bounded progress")
	}
	queueLimit := math.Max(500, capacityP95(idleQueue)*2)
	metrics := map[string]any{"idle_queue_ms": idleQueue, "idle_first_draft_ms": idleDraft, "loaded_queue_ms": loadedQueue, "loaded_first_draft_ms": loadedDraft, "queue_limit_ms": queueLimit, "queue_p95_ms": capacityP95(loadedQueue), "first_draft_delta_ms": capacityP95(loadedDraft) - capacityP95(idleDraft), "policy": "interactive-reserved"}
	metrics["cancel_ms"], metrics["approval_ms"] = cancelSamples, approvalSamples
	metrics["control_p95_ms"] = math.Max(capacityP95(cancelSamples), capacityP95(approvalSamples))
	metrics["background_intervals_ms"], metrics["background_interval_p95_ms"] = backgroundIntervals, capacityP95(backgroundIntervals)
	metrics["background_max_outstanding"], metrics["background_arrival_poll_ms"] = 4, 15
	data, _ := json.Marshal(metrics)
	fmt.Printf("NEXT_CAPACITY_METRICS %s\n", data)
	{
		if math.Max(capacityP95(cancelSamples), capacityP95(approvalSamples)) > 500 {
			t.Error("control interface p95 exceeds 500ms")
		}
		if capacityP95(loadedQueue) > queueLimit {
			t.Errorf("foreground queue p95 %.2fms exceeds %.2fms", capacityP95(loadedQueue), queueLimit)
		}
		if capacityP95(loadedDraft)-capacityP95(idleDraft) > 1000 {
			t.Error("first effective draft regressed by more than one second")
		}
	}
}
