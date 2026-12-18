package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/app"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/checkpoint"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
	"personal-agent/server/internal/testutil"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var ctx = context.Background()
var pool *pgxpool.Pool
var key = []byte("01234567890123456789012345678901")

func TestMain(m *testing.M) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		os.Exit(m.Run())
	}
	var e error
	cfg, parseErr := pgxpool.ParseConfig(url)
	if parseErr != nil {
		panic(parseErr)
	}
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "2000"
	pool, e = pgxpool.NewWithConfig(ctx, cfg)
	if e != nil {
		panic(e)
	}
	code := m.Run()
	pool.Close()
	os.Exit(code)
}
func require(t *testing.T, e error) {
	t.Helper()
	if e != nil {
		t.Fatal(e)
	}
}
func sql(t *testing.T, q string, args ...any) {
	t.Helper()
	_, e := pool.Exec(ctx, q, args...)
	require(t, e)
}
func count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var n int
	require(t, pool.QueryRow(ctx, q, args...).Scan(&n))
	return n
}
func setup(t *testing.T) (*auth.Service, *agent.Runtime, auth.Principal) {
	t.Helper()
	if pool == nil {
		t.Skip("TEST_DATABASE_URL required: real isolated PostgreSQL")
	}
	sql(t, "TRUNCATE users,checkpoints CASCADE")
	a := auth.New(pool)
	login, e := testutil.SignIn(ctx, pool, uuid.NewString()+"@example.invalid")
	require(t, e)
	p, e := a.Authenticate(ctx, login["access_token"].(string))
	require(t, e)
	return a, agent.New(pool, a, key), p
}
func user(t *testing.T, a *auth.Service) auth.Principal {
	t.Helper()
	email := uuid.NewString() + "@example.invalid"
	_, e := testutil.CreateAccount(ctx, a.Pool, email)
	require(t, e)
	l, e := testutil.SignIn(ctx, a.Pool, email)
	require(t, e)
	p, e := a.Authenticate(ctx, l["access_token"].(string))
	require(t, e)
	return p
}
func spec(aggregate string) agent.Spec {
	return agent.Spec{Aggregate: aggregate, Profile: "test-v1", Deadline: time.Now().Add(time.Minute), MaxSteps: 4, MaxCost: 100000}
}
func create(t *testing.T, r *agent.Runtime, p auth.Principal, s agent.Spec) string {
	t.Helper()
	id, e := r.Create(ctx, p, s)
	require(t, e)
	return id
}
func claim(t *testing.T, r *agent.Runtime, q string) agent.Lease {
	t.Helper()
	l, e := r.Claim(ctx, q)
	require(t, e)
	if l == nil {
		t.Fatal("no claim")
	}
	return *l
}
func expect(t *testing.T, e, target error) {
	t.Helper()
	if !errors.Is(e, target) {
		t.Fatalf("expected %v, got %v", target, e)
	}
}
func device(t *testing.T, a *auth.Service, p auth.Principal) (string, string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, e := ed25519.GenerateKey(rand.Reader)
	require(t, e)
	c, e := a.Challenge(ctx, p, uuid.NewString(), base64.StdEncoding.EncodeToString(pub), "")
	require(t, e)
	v, e := a.Register(ctx, p, c.ID, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(c.SigningPayload()))), "")
	require(t, e)
	return v["device_id"].(string), v["device_token"].(string), priv
}

func TestDeviceChallengeUsesPersistedSigningFields(t *testing.T) {
	a, _, p := setup(t)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require(t, err)
	c, err := a.Challenge(ctx, p, "AAABBBCC-ABCD-4567-8000-000000000001", base64.StdEncoding.EncodeToString(pub), "")
	require(t, err)
	_, err = a.Register(ctx, p, c.ID, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(c.SigningPayload()))), "")
	require(t, err)
}

func TestDeviceChallengeAfterKeyRotation(t *testing.T) {
	a, _, p := setup(t)
	id, _, _ := device(t, a, p)
	old, err := a.Challenge(ctx, auth.Principal{}, "", "", id)
	require(t, err)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require(t, err)
	sign := func(c auth.Challenge) string {
		return base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(c.SigningPayload())))
	}
	reg, err := a.Challenge(ctx, p, old.Installation, base64.StdEncoding.EncodeToString(pub), "")
	require(t, err)
	_, err = a.Register(ctx, p, reg.ID, sign(reg), "")
	require(t, err)
	refresh, err := a.Challenge(ctx, auth.Principal{}, "", "", id)
	require(t, err)
	if refresh.ID == old.ID {
		t.Fatal("challenge still bound to previous key")
	}
	_, err = a.Register(ctx, auth.Principal{}, refresh.ID, sign(refresh), id)
	require(t, err)
}

func TestIdentityProofRevocationAndIsolation(t *testing.T) {
	a, r, p := setup(t)
	other := user(t, a)
	pub, priv, e := ed25519.GenerateKey(rand.Reader)
	require(t, e)
	c, e := a.Challenge(ctx, p, uuid.NewString(), base64.StdEncoding.EncodeToString(pub), "")
	require(t, e)
	signature := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(c.SigningPayload())))
	_, e = a.Register(ctx, other, c.ID, signature, "")
	expect(t, e, fault.NotFound)
	_, e = a.Register(ctx, p, c.ID, base64.StdEncoding.EncodeToString(make([]byte, 64)), "")
	expect(t, e, fault.Unauthorized)
	d, e := a.Register(ctx, p, c.ID, signature, "")
	require(t, e)
	did := d["device_id"].(string)
	old := d["device_token"].(string)
	_, e = a.Register(ctx, p, c.ID, signature, "")
	expect(t, e, fault.Conflict)
	dp, e := a.Authenticate(ctx, old)
	require(t, e)
	_, e = a.Device(ctx, other, did)
	expect(t, e, fault.NotFound)
	_, e = r.Create(ctx, dp, spec("device-session-is-not-user"))
	expect(t, e, fault.Unauthorized)
	refresh, e := a.Challenge(ctx, auth.Principal{}, "", "", did)
	require(t, e)
	same, e := a.Challenge(ctx, auth.Principal{}, "", "", did)
	require(t, e)
	if same.ID != refresh.ID {
		t.Fatal("refresh amplification")
	}
	rotated, e := a.Register(ctx, auth.Principal{}, refresh.ID, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(refresh.SigningPayload()))), did)
	require(t, e)
	_, e = a.Authenticate(ctx, old)
	expect(t, e, fault.Unauthorized)
	_, e = a.Authenticate(ctx, rotated["device_token"].(string))
	require(t, e)
	s := spec("bound")
	s.OriginDevice = did
	rid := create(t, r, p, s)
	l := claim(t, r, "agent-shared")
	_, _, e = r.PrepareWait(ctx, l, "step", "device")
	require(t, e)
	require(t, a.RevokeDevice(ctx, p, did))
	expect(t, r.CheckLease(ctx, l), agent.ErrStale)
	_, e = a.Authenticate(ctx, rotated["device_token"].(string))
	expect(t, e, fault.Unauthorized)
	if count(t, "SELECT count(*) FROM run_slots WHERE run_id=$1", rid) != 0 || count(t, "SELECT count(*) FROM run_waits WHERE run_id=$1 AND state<>'canceled'", rid) != 0 {
		t.Fatal("revocation left blocked slot/wait")
	}
	create(t, r, p, spec("bound"))
	// Account deletion fences immediately; cleanup is a distinct durable control job.
	require(t, a.DeleteAccount(ctx, p))
	_, e = a.Authenticate(ctx, "usr_invalid")
	expect(t, e, fault.Unauthorized)
	_, e = r.Create(ctx, p, spec("deleted"))
	expect(t, e, fault.Unauthorized)
	ctl := claim(t, r, "control")
	if ctl.Kind != "account_erase" {
		t.Fatal(ctl.Kind)
	}
	require(t, a.Erase(ctx, p.UserID))
	require(t, r.Finish(ctx, ctl, nil, nil))
	if count(t, "SELECT count(*) FROM sessions WHERE user_id=$1", p.UserID) != 0 {
		t.Fatal("session not erased")
	}
}
func TestAppleSessionExpiryLogout(t *testing.T) {
	a, r, p := setup(t)
	var subject string
	require(t, pool.QueryRow(ctx, "SELECT subject FROM apple_identities WHERE user_id=$1", p.UserID).Scan(&subject))
	login, e := testutil.SignIn(ctx, pool, subject)
	require(t, e)
	fresh, e := a.Authenticate(ctx, login["access_token"].(string))
	require(t, e)
	did, token, _ := device(t, a, fresh)
	s := spec("logout")
	s.OriginDevice = did
	rid := create(t, r, fresh, s)
	lease := claim(t, r, "agent-shared")
	require(t, a.Logout(ctx, fresh))
	_, e = a.Authenticate(ctx, token)
	expect(t, e, fault.Unauthorized)
	expect(t, r.CheckLease(ctx, lease), agent.ErrStale)
	if count(t, "SELECT count(*) FROM run_slots WHERE run_id=$1", rid) != 0 {
		t.Fatal("logout slot stuck")
	}
	sql(t, "UPDATE sessions SET expires_at=now()-interval '1 second' WHERE token_hash=$1", p.TokenHash)
	_, e = r.Create(ctx, p, spec("expired"))
	expect(t, e, fault.Unauthorized)
}
func TestConcurrentClaimsFencingSlotsAndAttempts(t *testing.T) {
	_, r, p := setup(t)
	rid := create(t, r, p, spec("exclusive"))
	_, e := r.Create(ctx, p, spec("exclusive"))
	expect(t, e, fault.Conflict)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var got []agent.Lease
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l, e := r.Claim(ctx, "agent-shared")
			if e != nil {
				t.Error(e)
			}
			if l != nil {
				mu.Lock()
				got = append(got, *l)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(got) != 1 {
		t.Fatalf("claims=%d", len(got))
	}
	old := got[0]
	sql(t, "UPDATE jobs SET lease_until=now()-interval '1 second' WHERE id=$1", old.JobID)
	newer := claim(t, r, "agent-shared")
	if newer.Token == old.Token {
		t.Fatal("lease token reused")
	}
	expect(t, r.Renew(ctx, old), agent.ErrStale)
	expect(t, r.Finish(ctx, old, []byte("old"), nil), agent.ErrStale)
	_, e = r.Reserve(ctx, old, "stale", 1)
	expect(t, e, agent.ErrStale)
	cp := &agent.FencedStore{Runtime: r, Lease: old}
	expect(t, cp.Set(ctx, "stale", []byte("old")), agent.ErrStale)
	require(t, r.Finish(ctx, newer, []byte("new"), nil))
	fresh := create(t, r, p, spec("exclusive"))
	expect(t, r.Finish(ctx, old, nil, nil), agent.ErrStale)
	if count(t, "SELECT count(*) FROM run_slots WHERE run_id=$1", fresh) != 1 {
		t.Fatal("old completion released new run")
	}
	sql(t, "UPDATE jobs SET max_attempts=0 WHERE run_id=$1", fresh)
	l, e := r.Claim(ctx, "agent-shared")
	require(t, e)
	if l != nil {
		t.Fatal("attempt limit bypass")
	}
	v, e := r.Get(ctx, p, fresh)
	require(t, e)
	if v.State != "failed" {
		t.Fatal(v)
	}
	_ = rid
}
func TestAgentCapacityControlAndDeadline(t *testing.T) {
	a, r, p := setup(t)
	for i := 0; i < 4; i++ {
		create(t, r, p, spec(fmt.Sprint(i)))
	}
	first := claim(t, r, "agent-shared")
	_ = claim(t, r, "agent-shared")
	none, e := r.Claim(ctx, "agent-shared")
	require(t, e)
	if none != nil {
		t.Fatal("user capacity exceeded")
	}
	p2 := user(t, a)
	other := create(t, r, p2, spec("other"))
	l := claim(t, r, "agent-shared")
	if l.RunID != other {
		t.Fatal("busy user starved other")
	}
	sql(t, "INSERT INTO jobs(id,user_id,queue,kind,dedupe_key,state,deadline) VALUES($1,$2,'control','test','control','queued',now()+interval '1 minute')", uuid.NewString(), p.UserID)
	ctl := claim(t, r, "control")
	require(t, r.Finish(ctx, ctl, nil, nil))
	sql(t, "UPDATE runs SET deadline=now()-interval '1 second' WHERE id=$1", first.RunID)
	require(t, r.Sweep(ctx))
	expect(t, r.CheckLease(ctx, first), agent.ErrStale)
	if count(t, "SELECT count(*) FROM run_slots WHERE run_id=$1", first.RunID) != 0 {
		t.Fatal("expired slot")
	}
}
func TestDurableWaitEarlySignalAndIdempotency(t *testing.T) {
	a, r, p := setup(t)
	other := user(t, a)
	rid := create(t, r, p, spec("wait"))
	l := claim(t, r, "agent-shared")
	wait, cp, e := r.PrepareWait(ctx, l, "approval", "approval")
	require(t, e)
	if e = r.MarkWaitReady(ctx, l, wait); e == nil {
		t.Fatal("non-durable wait accepted")
	}
	_, _, e = r.PrepareWait(ctx, l, "parallel", "device")
	if e == nil {
		t.Fatal("unsupported parallel wait accepted")
	}
	signal := uuid.NewString()
	expect(t, r.Signal(ctx, other, wait, signal, "approved"), fault.NotFound)
	require(t, r.Signal(ctx, p, wait, signal, "approved"))
	require(t, r.Signal(ctx, p, wait, signal, "approved"))
	expect(t, r.Signal(ctx, p, wait, signal, "denied"), fault.Conflict)
	require(t, (&agent.FencedStore{Runtime: r, Lease: l}).Set(ctx, cp, []byte("synthetic-checkpoint")))
	require(t, r.MarkWaitReady(ctx, l, wait))
	require(t, r.Recover(ctx))
	require(t, r.Signal(ctx, p, wait, signal, "approved"))
	if count(t, "SELECT count(*) FROM jobs WHERE dedupe_key=$1", "resume:"+wait) != 1 {
		t.Fatal("duplicate wake")
	}
	next := claim(t, r, "agent-shared")
	answer, e := r.WaitDecision(ctx, next, wait)
	require(t, e)
	if answer != "approved" {
		t.Fatal(answer)
	}
	v, e := r.Get(ctx, p, rid)
	require(t, e)
	require(t, r.Cancel(ctx, p, rid, v.Version))
	require(t, r.Cancel(ctx, p, rid, v.Version))
	expect(t, r.Finish(ctx, next, nil, nil), agent.ErrStale)
}
func TestRecoverRequeuedCheckpoint(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprintf("early=%t", early), func(t *testing.T) {
			_, r, p := setup(t)
			create(t, r, p, spec("stop-before-wait-ready"))
			l := claim(t, r, "agent-shared")
			wait, cp, err := r.PrepareWait(ctx, l, "confirm", "approval")
			require(t, err)
			require(t, (&agent.FencedStore{Runtime: r, Lease: l}).Set(ctx, cp, []byte("synthetic")))
			if early {
				require(t, r.Signal(ctx, p, wait, uuid.NewString(), "approved"))
			}
			// A graceful stop retries the compute lease before MarkWaitReady.
			require(t, r.Retry(ctx, l, 0))
			noClaim := func() {
				t.Helper()
				next, err := r.Claim(ctx, "agent-shared")
				require(t, err)
				if next != nil {
					t.Fatal("unexpected compute job while waiting or resuming")
				}
			}
			noClaim()
			require(t, r.Recover(ctx))
			if !early {
				noClaim()
				require(t, r.Signal(ctx, p, wait, uuid.NewString(), "approved"))
			}
			resume := claim(t, r, "agent-shared")
			if resume.JobID == l.JobID || !bytes.Contains(resume.Payload, []byte(wait)) {
				t.Fatal("claimed original computation instead of resume")
			}
			noClaim()
			require(t, r.Finish(ctx, resume, nil, nil))
		})
	}
}

func TestBudgetSurvivesLeaseRestartCancelAndUnknown(t *testing.T) {
	_, r, p := setup(t)
	s := spec("budget")
	s.MaxSteps = 2
	s.MaxCost = 100
	rid := create(t, r, p, s)
	l := claim(t, r, "agent-shared")
	ticket, e := r.Reserve(ctx, l, "first", 60)
	require(t, e)
	require(t, r.Unknown(ctx, ticket))
	_, e = r.Reserve(ctx, l, "first", 60)
	expect(t, e, agent.ErrUncertain)
	_, e = r.Reserve(ctx, l, "excess", 41)
	expect(t, e, agent.ErrBudget)
	sql(t, "UPDATE jobs SET lease_until=now()-interval '1 second' WHERE id=$1", l.JobID)
	l2 := claim(t, r, "agent-shared")
	_, e = r.Reserve(ctx, l2, "first", 60)
	expect(t, e, agent.ErrUncertain)
	second, e := r.Reserve(ctx, l2, "second", 40)
	require(t, e)
	_, e = r.Reserve(ctx, l2, "third", 1)
	expect(t, e, agent.ErrBudget)
	v, e := r.Get(ctx, p, rid)
	require(t, e)
	expect(t, r.Cancel(ctx, p, rid, v.Version-1), fault.Conflict)
	require(t, r.Cancel(ctx, p, rid, v.Version))
	require(t, r.Settle(ctx, ticket, 30, "usage-a", []byte("late secret")))
	require(t, r.Settle(ctx, ticket, 30, "usage-a", []byte("late secret")))
	expect(t, r.Settle(ctx, ticket, 31, "changed", nil), fault.Conflict)
	require(t, r.Settle(ctx, second, 20, "usage-b", []byte("late second")))
	if count(t, "SELECT count(*) FROM model_steps WHERE result IS NOT NULL") != 0 {
		t.Fatal("canceled output resurrected")
	}
	if count(t, "SELECT count(*) FROM budgets WHERE used_cost=50 AND reserved_cost=0 AND steps_used=2") != 1 {
		t.Fatal("cost ledger lost")
	}
	var bid string
	require(t, pool.QueryRow(ctx, "SELECT budget_id::text FROM runs WHERE id=$1", rid).Scan(&bid))
	s = spec("child")
	s.BudgetID = bid
	child := create(t, r, p, s)
	lc := claim(t, r, "agent-shared")
	if lc.RunID != child {
		t.Fatal(lc)
	}
	_, e = r.Reserve(ctx, lc, "fourth", 1)
	expect(t, e, agent.ErrBudget)
}

// The test model substitutes only the external LLM. SDK, stateful tool and checkpoint store are real.
type deterministic struct {
	calls int
	fail  bool
}

func (m *deterministic) Generate(ctx context.Context, in []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	m.calls++
	if m.fail {
		return nil, errors.New("synthetic provider lost response")
	}
	var v *schema.Message
	for _, msg := range in {
		if msg.Role == schema.Tool {
			v = schema.AssistantMessage("M0_RECOVERED", nil)
		}
	}
	if v == nil {
		v = schema.AssistantMessage("", []schema.ToolCall{{ID: "synthetic-read", Type: "function", Function: schema.FunctionCall{Name: "read_confirmed", Arguments: `{}`}}})
	}
	v.ResponseMeta = &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}}
	return v, nil
}
func (m *deterministic) Stream(ctx context.Context, in []*schema.Message, o ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	v, e := m.Generate(ctx, in, o...)
	if e != nil {
		return nil, e
	}
	return schema.StreamReaderFromArray([]*schema.Message{v}), nil
}
func TestOverBudgetResultCannotBeReplayed(t *testing.T) {
	_, r, p := setup(t)
	create(t, r, p, spec("over-budget"))
	l := claim(t, r, "agent-shared")
	ticket, err := r.Reserve(ctx, l, "large", 10)
	require(t, err)
	require(t, r.Settle(ctx, ticket, 11, "over-bound", []byte("synthetic answer")))
	if count(t, "SELECT count(*) FROM model_steps WHERE id=$1 AND actual_cost=11 AND result IS NULL", ticket.ID) != 1 {
		t.Error("over-bound result must record actual usage without caching the answer")
	}
	require(t, r.Retry(ctx, l, 0))
	next := claim(t, r, "agent-shared")
	_, err = r.Reserve(ctx, next, "large", 10)
	expect(t, err, agent.ErrBudget)
}

func TestBudgetedModelCachesAndUnknownDoesNotRetry(t *testing.T) {
	_, r, p := setup(t)
	create(t, r, p, spec("model"))
	l := claim(t, r, "agent-shared")
	m := &deterministic{}
	bm := &agent.BudgetedModel{Runtime: r, Lease: l, Inner: m, ModelID: "synthetic", Pricing: agent.Pricing{Version: "test-v1", InputRate: 1000000, OutputRate: 1000000, MaxOutput: 32}}
	_, e := bm.Generate(ctx, []*schema.Message{schema.UserMessage("fixed")})
	require(t, e)
	_, e = bm.Generate(ctx, []*schema.Message{schema.UserMessage("fixed")})
	require(t, e)
	if m.calls != 1 {
		t.Fatal("cache caused second provider call")
	}
	m.fail = true
	_, e = bm.Generate(ctx, []*schema.Message{schema.UserMessage("lost")})
	if e == nil {
		t.Fatal("provider error swallowed")
	}
	_, e = bm.Generate(ctx, []*schema.Message{schema.UserMessage("lost")})
	expect(t, e, agent.ErrUncertain)
	if m.calls != 2 {
		t.Fatal("unknown retried")
	}
}

type confirm struct {
	rt    *agent.Runtime
	lease agent.Lease
	wait  string
}

func (c *confirm) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "read_confirmed", Desc: "Synthetic read only", ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{})}, nil
}
func (c *confirm) InvokableRun(ctx context.Context, args string, _ ...tool.Option) (string, error) {
	resumed, has, state := tool.GetInterruptState[string](ctx)
	if !resumed {
		return "", tool.StatefulInterrupt(ctx, "pending", c.wait)
	}
	if !has || state != c.wait || args != `{}` {
		return "", errors.New("restored arguments differ")
	}
	decision, e := c.rt.WaitDecision(ctx, c.lease, state)
	if e != nil {
		return "", e
	}
	if decision != "approved" {
		return "", errors.New("denied")
	}
	return "synthetic read completed", nil
}
func TestSDKProcess(t *testing.T) {
	mode := os.Getenv("M0_CHILD")
	if mode == "" {
		t.Skip("subprocess only")
	}
	if pool == nil {
		t.Fatal("missing PG")
	}
	a := auth.New(pool)
	r := agent.New(pool, a, key)
	l := claim(t, r, "agent-shared")
	wait, cp, e := r.PrepareWait(ctx, l, "confirm", "approval")
	require(t, e)
	bm := &agent.BudgetedModel{Runtime: r, Lease: l, Inner: &deterministic{}, ModelID: "synthetic", Pricing: agent.Pricing{Version: "test-v1", InputRate: 1000000, OutputRate: 1000000, MaxOutput: 32}}
	sdk, e := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{Name: "m0", Description: "synthetic", Model: bm, MaxIterations: 3, ToolsConfig: adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: []tool.BaseTool{&confirm{r, l, wait}}}}})
	require(t, e)
	runner := adk.NewRunner(ctx, adk.RunnerConfig{Agent: sdk, CheckPointStore: &agent.FencedStore{Runtime: r, Lease: l}})
	var it *adk.AsyncIterator[*adk.AgentEvent]
	if mode == "start" {
		it = runner.Run(ctx, []*schema.Message{schema.UserMessage("synthetic confirm")}, adk.WithCheckPointID(cp))
	} else {
		it, e = runner.Resume(ctx, cp)
		require(t, e)
	}
	interrupted := false
	answer := ""
	for {
		v, ok := it.Next()
		if !ok {
			break
		}
		require(t, v.Err)
		if v.Action != nil && v.Action.Interrupted != nil {
			interrupted = true
		}
		if v.Output != nil && v.Output.MessageOutput != nil {
			m, e := v.Output.MessageOutput.GetMessage()
			require(t, e)
			if m != nil && len(m.ToolCalls) == 0 && m.Role == schema.Assistant {
				answer = m.Content
			}
		}
	}
	if mode == "start" {
		if !interrupted {
			t.Fatal("not interrupted")
		}
		cpstore, e := checkpoint.NewWithProfile(pool, key, l.UserID, l.RunID, l.Profile)
		require(t, e)
		_, exists, e := cpstore.Get(ctx, cp)
		require(t, e)
		if !exists {
			t.Fatal("root not durable")
		}
		fmt.Printf("CHILD_START pid=%d\n", os.Getpid())
		os.Exit(0)
	} // Deliberately exit before MarkWaitReady: crash window.
	if interrupted || answer != "M0_RECOVERED" {
		t.Fatalf("resume failed answer=%q interrupt=%v", answer, interrupted)
	}
	require(t, r.Finish(ctx, l, []byte(answer), nil))
	fmt.Printf("CHILD_RESUMED pid=%d\n", os.Getpid())
}
func TestEinoCrashWindowAcrossProcesses(t *testing.T) {
	_, r, p := setup(t)
	rid := create(t, r, p, spec("process"))
	child := func(mode string) string {
		cmd := exec.Command(os.Args[0], "-test.run=^TestSDKProcess$", "-test.v")
		cmd.Env = append(os.Environ(), "M0_CHILD="+mode)
		b, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("child: %v %s", e, b)
		}
		return string(b)
	}
	start := child("start")
	if !strings.Contains(start, "CHILD_START") {
		t.Fatal(start)
	}
	var wait string
	require(t, pool.QueryRow(ctx, "SELECT id::text FROM run_waits WHERE run_id=$1", rid).Scan(&wait))
	sid := uuid.NewString()
	require(t, r.Signal(ctx, p, wait, sid, "approved"))
	sql(t, "UPDATE jobs SET lease_until=now()-interval '1 second' WHERE run_id=$1", rid)
	if l, e := r.Claim(ctx, "agent-shared"); e != nil || l != nil {
		t.Fatalf("claimed durable pending wait: %v %v", l, e)
	}
	require(t, r.Recover(ctx))
	require(t, r.Recover(ctx))
	resume := child("resume")
	if !strings.Contains(resume, "CHILD_RESUMED") {
		t.Fatal(resume)
	}
	v, e := r.Get(ctx, p, rid)
	require(t, e)
	if v.State != "succeeded" {
		t.Fatal(v)
	}
	require(t, r.Signal(ctx, p, wait, sid, "approved"))
	l, e := r.Claim(ctx, "agent-shared")
	require(t, e)
	if l != nil {
		t.Fatal("duplicate run resurrected")
	}
	if count(t, "SELECT count(*) FROM model_steps WHERE state='settled'") != 2 {
		t.Fatal("unexpected model executions")
	}
	t.Log(strings.TrimSpace(start), strings.TrimSpace(resume))
}
func TestWorkersResumeRetryAndCancel(t *testing.T) {
	_, r, p := setup(t)
	rid := create(t, r, p, spec("workers"))
	entered := make(chan struct{}, 1)
	w := &jobs.Workers{Backend: r, Poll: 10 * time.Millisecond, Heartbeat: 20 * time.Millisecond, Handlers: map[string]jobs.Handler{"run/test-v1": func(ctx context.Context, l jobs.Lease) ([]byte, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}}}
	runctx, stop := context.WithCancel(ctx)
	wait := w.Start(runctx)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("worker not running")
	}
	stop()
	wait()
	v, e := r.Get(ctx, p, rid)
	require(t, e)
	if v.State != "retry_wait" {
		t.Fatal(v)
	}
	sql(t, "UPDATE jobs SET available_at=now() WHERE run_id=$1", rid)
	runctx, stop = context.WithCancel(ctx)
	wait = w.Start(runctx)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("retry not running")
	}
	v, e = r.Get(ctx, p, rid)
	require(t, e)
	require(t, r.Cancel(ctx, p, rid, v.Version))
	w.Cancel(rid)
	stop()
	wait()
	v, e = r.Get(ctx, p, rid)
	require(t, e)
	if v.State != "canceled" {
		t.Fatal("cancel resurrected", v)
	}
}

func TestIdentityHTTP(t *testing.T) {
	a, rt, p := setup(t)
	rid := create(t, rt, p, spec("http-wait"))
	lease := claim(t, rt, "agent-shared")
	wait, cp, err := rt.PrepareWait(ctx, lease, "http", "approval")
	require(t, err)
	require(t, (&agent.FencedStore{Runtime: rt, Lease: lease}).Set(ctx, cp, []byte("synthetic")))
	require(t, rt.MarkWaitReady(ctx, lease, wait))
	var email string
	require(t, pool.QueryRow(ctx, "SELECT email FROM users WHERE id=$1", p.UserID).Scan(&email))
	listener, e := net.Listen("tcp", "127.0.0.1:0")
	require(t, e)
	addr := listener.Addr().String()
	listener.Close()
	runctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- app.Serve(runctx, addr, pool, key, testutil.Apple().Provider()) }()
	defer func() {
		stop()
		select {
		case e := <-done:
			require(t, e)
		case <-time.After(8 * time.Second):
			t.Error("HTTP shutdown timeout")
		}
	}()
	client := &http.Client{Timeout: 2 * time.Second}
	base := "http://" + addr
	request := func(method, path, token string, body any) (int, map[string]any) {
		t.Helper()
		var b []byte
		if body != nil {
			b, _ = json.Marshal(body)
		}
		req, e := http.NewRequest(method, base+path, strings.NewReader(string(b)))
		require(t, e)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, e := client.Do(req)
		require(t, e)
		defer resp.Body.Close()
		var out map[string]any
		if resp.StatusCode == 204 {
			body, err := io.ReadAll(resp.Body)
			require(t, err)
			if len(body) != 0 || resp.ContentLength > 0 {
				t.Fatalf("unexpected response body for %s %s (204)", method, path)
			}
		} else {
			require(t, json.NewDecoder(resp.Body).Decode(&out))
		}
		if resp.Header.Get("X-Request-ID") == "" {
			t.Fatal("missing request id")
		}
		return resp.StatusCode, out
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		resp, e := client.Get(base + "/healthz")
		if e == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(e)
		}
		time.Sleep(10 * time.Millisecond)
	}
	code, challenge := request("POST", "/v1/auth/apple/challenges", "", nil)
	if code != 201 {
		t.Fatal(code, challenge)
	}
	authorization := testutil.Apple().Grant(email, challenge["nonce"].(string))
	authorization.ChallengeToken = challenge["challenge_token"].(string)
	code, login := request("POST", "/v1/auth/apple/sessions", "", authorization)
	if code != 201 {
		t.Fatal(code, login)
	}
	token := login["access_token"].(string)
	code, run := request("GET", "/v1/runs/"+rid, token, nil)
	if code != 200 || run["state"] != "waiting_approval" {
		t.Fatal(code, run)
	}
	version := int64(run["run_version"].(float64))
	code, _ = request("POST", "/v1/runs/"+rid+"/cancel", token, map[string]any{"expected_version": version - 1})
	if code != 409 {
		t.Fatal(code)
	}
	for i := 0; i < 2; i++ {
		code, _ = request("POST", "/v1/runs/"+rid+"/cancel", token, map[string]any{"expected_version": version})
		if code != 200 {
			t.Fatal(code)
		}
	}

	code, _ = request("POST", "/v1/auth/apple/sessions", "", map[string]any{"challenge_token": "invalid", "identity_token": "invalid", "authorization_code": "invalid"})
	if code != 401 {
		t.Fatal(code)
	}
	pub, private, e := ed25519.GenerateKey(rand.Reader)
	require(t, e)
	code, c := request("POST", "/v1/devices/challenges", token, map[string]any{"installation_id": uuid.NewString(), "public_key": base64.StdEncoding.EncodeToString(pub)})
	if code != 201 {
		t.Fatal(code, c)
	}
	code, d := request("POST", "/v1/devices", token, map[string]any{"challenge_id": c["challenge_id"], "signature": base64.StdEncoding.EncodeToString(ed25519.Sign(private, []byte(c["signing_payload"].(string))))})
	if code != 201 {
		t.Fatal(code, d)
	}
	did := d["device_id"].(string)
	dt := d["device_token"].(string)
	code, _ = request("GET", "/v1/devices/"+did, dt, nil)
	if code != 200 {
		t.Fatal(code)
	}
	code, _ = request("GET", "/v1/runs/"+uuid.NewString(), dt, nil)
	if code != 401 {
		t.Fatal("device could manage run", code)
	}
	code, _ = request("DELETE", "/v1/devices/"+did, token, nil)
	if code != 204 {
		t.Fatal(code)
	}
	code, _ = request("GET", "/v1/devices/"+did, dt, nil)
	if code != 401 {
		t.Fatal(code)
	}
	code, _ = request("DELETE", "/v1/account", token, nil)
	if code != 202 {
		t.Fatal(code)
	}
	end := time.Now().Add(3 * time.Second)
	for count(t, "SELECT count(*) FROM sessions WHERE user_id=$1", p.UserID) > 0 {
		if time.Now().After(end) {
			t.Fatal("erase worker did not run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	replacement, e := testutil.SignIn(ctx, a.Pool, email)
	require(t, e)
	if replacement["user_id"] == p.UserID {
		t.Fatal("deleted account was resurrected")
	}
}

func TestDeviceExpiryAndIndependentCloudRun(t *testing.T) {
	a, r, p := setup(t)
	did, token, _ := device(t, a, p)
	_, second, _ := device(t, a, p)
	dp, e := a.Authenticate(ctx, second)
	require(t, e)
	_, e = a.Device(ctx, dp, did)
	expect(t, e, fault.NotFound)
	sql(t, "UPDATE device_tokens SET expires_at=now()-interval '1 second' WHERE token_hash=$1", auth.Digest(token))
	_, e = a.Authenticate(ctx, token)
	expect(t, e, fault.Unauthorized)
	c, e := a.Challenge(ctx, auth.Principal{}, "", "", did)
	require(t, e)
	sql(t, "UPDATE device_challenges SET expires_at=now()-interval '1 second' WHERE id=$1", c.ID)
	// Existing proof cannot be reused after server-side expiry, even with the correct key.
	pub, priv, e := ed25519.GenerateKey(rand.Reader)
	require(t, e)
	c, e = a.Challenge(ctx, p, uuid.NewString(), base64.StdEncoding.EncodeToString(pub), "")
	require(t, e)
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(c.SigningPayload())))
	sql(t, "UPDATE device_challenges SET expires_at=now()-interval '1 second' WHERE id=$1", c.ID)
	_, e = a.Register(ctx, p, c.ID, sig, "")
	expect(t, e, fault.Conflict)
	rid := create(t, r, p, spec("cloud"))
	l := claim(t, r, "agent-shared")
	require(t, a.RevokeDevice(ctx, p, did))
	require(t, r.CheckLease(ctx, l))
	require(t, r.Finish(ctx, l, []byte("cloud done"), nil))
	v, e := r.Get(ctx, p, rid)
	require(t, e)
	if v.State != "succeeded" {
		t.Fatal(v)
	}
}
func TestConcurrentSharedBudgetAndCanceledModel(t *testing.T) {
	_, r, p := setup(t)
	s := spec("race-a")
	s.MaxCost = 100
	s.MaxSteps = 1
	rid := create(t, r, p, s)
	var budget string
	require(t, pool.QueryRow(ctx, "SELECT budget_id::text FROM runs WHERE id=$1", rid).Scan(&budget))
	s.Aggregate = "race-b"
	s.BudgetID = budget
	create(t, r, p, s)
	one := claim(t, r, "agent-shared")
	two := claim(t, r, "agent-shared")
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i, l := range []agent.Lease{one, two} {
		wg.Add(1)
		go func(i int, l agent.Lease) {
			defer wg.Done()
			_, e := r.Reserve(ctx, l, fmt.Sprint(i), 80)
			mu.Lock()
			defer mu.Unlock()
			if e == nil {
				wins++
			} else if !errors.Is(e, agent.ErrBudget) {
				t.Error(e)
			}
		}(i, l)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("budget winners=%d", wins)
	}
	// Real wrapper receives a late successful usage result after cancellation.
	v, e := r.Get(ctx, p, one.RunID)
	require(t, e)
	require(t, r.Cancel(ctx, p, one.RunID, v.Version))
	v, e = r.Get(ctx, p, two.RunID)
	require(t, e)
	require(t, r.Cancel(ctx, p, two.RunID, v.Version))
	create(t, r, p, spec("late-model"))
	lease := claim(t, r, "agent-shared")
	entered := make(chan struct{})
	release := make(chan struct{})
	bm := &agent.BudgetedModel{Runtime: r, Lease: lease, Inner: &lateModel{entered: entered, release: release}, ModelID: "synthetic", Pricing: agent.Pricing{Version: "test-v1", InputRate: 1000000, OutputRate: 1000000, MaxOutput: 32}}
	finished := make(chan error, 1)
	go func() {
		_, e := bm.Generate(ctx, []*schema.Message{schema.UserMessage("synthetic late")})
		finished <- e
	}()
	<-entered
	v, e = r.Get(ctx, p, lease.RunID)
	require(t, e)
	require(t, r.Cancel(ctx, p, lease.RunID, v.Version))
	close(release)
	expect(t, <-finished, agent.ErrStale)
	if count(t, "SELECT count(*) FROM model_steps WHERE run_id=$1 AND state='settled' AND result IS NULL", lease.RunID) != 1 {
		t.Fatal("late usage not recorded without body")
	}
	expect(t, (&agent.FencedStore{Runtime: r, Lease: lease}).Set(ctx, "late", []byte("invalid")), agent.ErrStale)
}

type lateModel struct{ entered, release chan struct{} }

func (m *lateModel) Generate(ctx context.Context, msg []*schema.Message, o ...model.Option) (*schema.Message, error) {
	close(m.entered)
	<-m.release
	return (&deterministic{}).Generate(ctx, msg, o...)
}
func (m *lateModel) Stream(ctx context.Context, msg []*schema.Message, o ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("not used")
}
func TestWaitDenialExpiryAndCorruptRecoveryDoNotBlockOthers(t *testing.T) {
	_, r, p := setup(t)
	type waiting struct{ run, wait, cp string }
	var work []waiting
	for _, name := range []string{"bad", "good"} {
		rid := create(t, r, p, spec(name))
		l := claim(t, r, "agent-shared")
		w, cp, e := r.PrepareWait(ctx, l, "step", "approval")
		require(t, e)
		require(t, (&agent.FencedStore{Runtime: r, Lease: l}).Set(ctx, cp, []byte("synthetic checkpoint")))
		require(t, r.MarkWaitReady(ctx, l, w))
		work = append(work, waiting{rid, w, cp})
	}
	for _, w := range work {
		require(t, r.Signal(ctx, p, w.wait, uuid.NewString(), "denied"))
	}
	sql(t, "UPDATE checkpoints SET encrypted_payload=decode('00','hex') WHERE run_id=$1", work[0].run)
	for i := 0; i < 2; i++ {
		l := claim(t, r, "agent-shared")
		var w waiting
		for _, candidate := range work {
			if candidate.run == l.RunID {
				w = candidate
			}
		}
		decision, e := r.WaitDecision(ctx, l, w.wait)
		require(t, e)
		if decision != "denied" {
			t.Fatal("denial lost")
		}
		_, _, e = (&agent.FencedStore{Runtime: r, Lease: l}).Get(ctx, w.cp)
		if w.run == work[0].run {
			if e == nil {
				t.Fatal("corrupt state accepted")
			}
			require(t, r.Finish(ctx, l, nil, e))
		} else {
			require(t, e)
			require(t, r.Finish(ctx, l, nil, errors.New("denied")))
		}
	}
	if count(t, "SELECT count(*) FROM runs WHERE state='failed'") != 2 || count(t, "SELECT count(*) FROM run_slots") != 0 {
		t.Fatal("partial failure swallowed other run")
	}
	rid := create(t, r, p, spec("expired-wait"))
	l := claim(t, r, "agent-shared")
	w, cp, e := r.PrepareWait(ctx, l, "step", "approval")
	require(t, e)
	require(t, (&agent.FencedStore{Runtime: r, Lease: l}).Set(ctx, cp, []byte("synthetic")))
	require(t, r.MarkWaitReady(ctx, l, w))
	sql(t, "UPDATE runs SET deadline=now()-interval '1 second' WHERE id=$1", rid)
	require(t, r.Sweep(ctx))
	require(t, r.Signal(ctx, p, w, uuid.NewString(), "approved"))
	require(t, r.Recover(ctx))
	if count(t, "SELECT count(*) FROM jobs WHERE dedupe_key=$1", "resume:"+w) != 0 {
		t.Fatal("expired wait woke")
	}
}

func TestAccountCleanupRetriesAndStoredSecrets(t *testing.T) {
	a, r, p := setup(t)
	var encrypted []byte
	require(t, pool.QueryRow(ctx, "SELECT refresh_token_ciphertext FROM apple_identities WHERE user_id=$1", p.UserID).Scan(&encrypted))
	if len(encrypted) == 0 || bytes.Contains(encrypted, []byte("synthetic-refresh")) {
		t.Fatal("Apple refresh token stored in plaintext")
	}
	if count(t, "SELECT count(*) FROM sessions WHERE user_id=$1 AND octet_length(token_hash)=32", p.UserID) != 1 {
		t.Fatal("raw token stored")
	}
	require(t, a.DeleteAccount(ctx, p))
	var calls atomic.Int32
	done := make(chan struct{}, 1)
	w := &jobs.Workers{Backend: r, Poll: 10 * time.Millisecond, Heartbeat: 50 * time.Millisecond, Handlers: map[string]jobs.Handler{"account_erase": func(ctx context.Context, l jobs.Lease) ([]byte, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("synthetic temporary cleanup dependency error")
		}
		e := a.Erase(ctx, l.UserID)
		if e == nil {
			done <- struct{}{}
		}
		return nil, e
	}}}
	runctx, stop := context.WithCancel(ctx)
	wait := w.Start(runctx)
	defer func() { stop(); wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cleanup did not retry")
	}
	if calls.Load() != 2 || count(t, "SELECT count(*) FROM sessions WHERE user_id=$1", p.UserID) != 0 {
		t.Fatal("cleanup recovery failed")
	}
}
func TestDatabaseErrorsAreNotAbsence(t *testing.T) {
	a, r, p := setup(t)
	rid := create(t, r, p, spec("dependency"))
	l := claim(t, r, "agent-shared")
	// Fault uses a closed private pool; real pgx error conversion is exercised, not a mocked DISABLED flag.
	cfg, e := pgxpool.ParseConfig(os.Getenv("TEST_DATABASE_URL"))
	require(t, e)
	unavailable, e := pgxpool.NewWithConfig(ctx, cfg)
	require(t, e)
	unavailable.Close()
	badAuth := auth.New(unavailable)
	badRuntime := agent.New(unavailable, badAuth, key)
	checks := []func() error{
		func() error { _, e := badAuth.Authenticate(ctx, "usr_synthetic"); return e },
		func() error {
			_, e := testutil.SignIn(ctx, badAuth.Pool, "synthetic@example.invalid")
			return e
		},
		func() error { _, e := badRuntime.Get(ctx, p, rid); return e },
		func() error { _, e := badRuntime.Claim(ctx, "agent-shared"); return e },
		func() error { return badRuntime.Recover(ctx) }, func() error { return badRuntime.Sweep(ctx) },
		func() error { return badRuntime.CheckLease(ctx, l) },
	}
	for _, call := range checks {
		e := call()
		if e == nil || errors.Is(e, fault.NotFound) || errors.Is(e, fault.Unauthorized) {
			t.Fatalf("dependency error classified as absence: %v", e)
		}
		status, _, _ := fault.Public(e)
		if status != 503 {
			t.Fatal(status)
		}
	}
	require(t, r.CheckLease(ctx, l))
	v, e := r.Get(ctx, p, rid)
	require(t, e)
	if v.State != "running" {
		t.Fatal("lookup failure changed state")
	}
	_ = a
}
