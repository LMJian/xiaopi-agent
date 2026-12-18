package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/checkpoint"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
	"time"
)

type Ticket struct {
	ID, UserID, RunID, Token string
	Reserved                 int64
	Cached                   []byte
}

func (r *Runtime) Reserve(ctx context.Context, l Lease, step string, cost int64) (Ticket, error) {
	t := Ticket{ID: uuid.NewString(), UserID: l.UserID, RunID: l.RunID, Token: l.Token, Reserved: cost}
	if cost < 1 || cost > 1_000_000_000_000 || step == "" {
		return t, fault.Invalid
	}
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return t, e
	}
	defer tx.Rollback(ctx)
	if e = r.fence(ctx, tx, l); e != nil {
		return t, e
	}
	var budget string
	if e = tx.QueryRow(ctx, "SELECT budget_id::text FROM runs WHERE id=$1", l.RunID).Scan(&budget); e != nil {
		return t, e
	}
	var state string
	var cached []byte
	var oldRun string
	var overBudget bool
	e = tx.QueryRow(ctx, "SELECT id::text,run_id::text,state,result,reserved_cost,COALESCE(actual_cost>reserved_cost,false) FROM model_steps WHERE budget_id=$1 AND step_key=$2", budget, step).Scan(&t.ID, &oldRun, &state, &cached, &t.Reserved, &overBudget)
	if e == nil {
		if overBudget {
			return t, ErrBudget
		}
		if state != "settled" || len(cached) == 0 {
			return t, ErrUncertain
		}
		store, e := checkpoint.New(r.Pool, r.Key, l.UserID, oldRun)
		if e != nil {
			return t, e
		}
		t.Cached, e = store.Decode("model:"+t.ID, cached)
		return t, e
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return t, e
	}
	t.Reserved = cost
	tag, e := tx.Exec(ctx, `UPDATE budgets SET steps_used=steps_used+1,reserved_cost=reserved_cost+$2 WHERE id=$1 AND steps_used<max_steps AND used_cost+reserved_cost+$2<=max_cost`, budget, cost)
	if e != nil {
		return t, e
	}
	if tag.RowsAffected() != 1 {
		return t, ErrBudget
	}
	if _, e = tx.Exec(ctx, "INSERT INTO model_steps(id,user_id,budget_id,run_id,step_key,lease_token,reserved_cost,state) VALUES($1,$2,$3,$4,$5,$6,$7,'reserved')", t.ID, l.UserID, budget, l.RunID, step, l.Token, cost); e != nil {
		return t, e
	}
	return t, tx.Commit(ctx)
}
func (r *Runtime) Unknown(ctx context.Context, t Ticket) error {
	_, e := r.Pool.Exec(ctx, "UPDATE model_steps SET state='unknown' WHERE id=$1 AND user_id=$2 AND lease_token=$3 AND state='reserved'", t.ID, t.UserID, t.Token)
	return e
}

// Settlement records cost facts even after cancellation; only a still-valid lease may cache model output.
func (r *Runtime) Settle(ctx context.Context, t Ticket, cost int64, usage string, result []byte) error {
	if cost < 0 || cost > 1_000_000_000_000 {
		return fault.Invalid
	}
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e = auth.Lock(ctx, tx, t.UserID, false); e != nil {
		return e
	}
	var budget, state string
	var oldUsage *string
	var reserved int64
	e = tx.QueryRow(ctx, "SELECT budget_id::text,state,usage_digest,reserved_cost FROM model_steps WHERE id=$1 AND user_id=$2 AND lease_token=$3 FOR UPDATE", t.ID, t.UserID, t.Token).Scan(&budget, &state, &oldUsage, &reserved)
	if e != nil {
		return e
	}
	if state == "settled" {
		if oldUsage == nil || *oldUsage != usage {
			return fault.Conflict
		}
		return tx.Commit(ctx)
	}
	var encrypted []byte
	var valid bool
	if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs r JOIN jobs j ON j.id=r.active_job JOIN users u ON u.id=r.user_id JOIN user_control c ON c.user_id=u.id LEFT JOIN devices d ON d.id=r.origin_device WHERE r.id=$1 AND r.user_id=$2 AND r.state='running' AND r.lease_token=$3 AND j.lease_token=$3 AND j.lease_until>now() AND j.state='leased' AND u.active AND r.auth_epoch=c.auth_epoch AND r.deadline>now() AND (r.origin_device IS NULL OR (d.active AND d.registration_version=r.device_version)))`, t.RunID, t.UserID, t.Token).Scan(&valid); e != nil {
		return e
	}
	if valid && cost <= reserved && len(result) > 0 {
		store, e := checkpoint.New(r.Pool, r.Key, t.UserID, t.RunID)
		if e != nil {
			return e
		}
		encrypted, e = store.Encode("model:"+t.ID, result)
		if e != nil {
			return e
		}
	}
	if _, e = tx.Exec(ctx, "UPDATE budgets SET reserved_cost=reserved_cost-$2,used_cost=used_cost+$3 WHERE id=$1 AND reserved_cost>=$2", budget, reserved, cost); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, "UPDATE model_steps SET state='settled',actual_cost=$2,usage_digest=$3,result=$4 WHERE id=$1", t.ID, cost, usage, encrypted); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

type Pricing struct {
	Version               string
	InputRate, OutputRate int64
	MaxOutput             int
}

func (p Pricing) cost(input, output int) (int64, error) {
	if p.Version == "" || p.InputRate < 1 || p.OutputRate < 1 || p.InputRate > 10_000_000_000 || p.OutputRate > 10_000_000_000 || input < 0 || output < 0 || input > 1<<20 || output > 1<<20 {
		return 0, fault.Invalid
	}
	return (int64(input)*p.InputRate + int64(output)*p.OutputRate + 999999) / 1000000, nil
}

type BudgetedModel struct {
	Runtime *Runtime
	Lease   Lease
	Inner   model.BaseChatModel
	Pricing Pricing
	ModelID string
}

func (m *BudgetedModel) Generate(ctx context.Context, messages []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	raw, e := json.Marshal(messages)
	if e != nil {
		return nil, e
	}
	if m.ModelID == "" || m.Pricing.Version != m.Lease.Profile || len(raw) > 64*1024 || m.Pricing.MaxOutput < 1 || m.Pricing.MaxOutput > 4096 {
		return nil, fault.Invalid
	}
	bound, e := m.Pricing.cost(len(raw)+4096, m.Pricing.MaxOutput)
	if e != nil {
		return nil, e
	}
	fingerprint := sha256.Sum256(append([]byte(m.ModelID+":"+m.Lease.Profile+":"), raw...))
	t, e := m.Runtime.Reserve(ctx, m.Lease, hex.EncodeToString(fingerprint[:]), bound)
	if e != nil {
		return nil, e
	}
	if len(t.Cached) > 0 {
		jobs.Observe(jobs.WithObservation(ctx, m.Lease), "model_finished", "result", "reused", "model_step_id", t.ID)
		var v schema.Message
		e = json.Unmarshal(t.Cached, &v)
		return &v, e
	}
	output, e := m.Inner.Generate(ctx, messages, append(opts, model.WithMaxTokens(m.Pricing.MaxOutput))...)
	if e != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = m.Runtime.Unknown(cleanup, t)
		return nil, e
	}
	if output == nil || output.ResponseMeta == nil || output.ResponseMeta.Usage == nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = m.Runtime.Unknown(cleanup, t)
		return nil, ErrUncertain
	}
	u := output.ResponseMeta.Usage
	actual, e := m.Pricing.cost(u.PromptTokens, u.CompletionTokens)
	if e != nil {
		return nil, e
	}
	encoded, e := json.Marshal(output)
	if e != nil {
		return nil, e
	}
	digest := sha256.Sum256([]byte(m.Pricing.Version + ":" + string(mustJSON(u))))
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if e = m.Runtime.Settle(cleanup, t, actual, hex.EncodeToString(digest[:]), encoded); e != nil {
		return nil, e
	}
	if e = m.Runtime.CheckLease(ctx, m.Lease); e != nil {
		return nil, e
	}
	if actual > bound {
		return nil, ErrBudget
	}
	return output, nil
}
func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }
func (m *BudgetedModel) Stream(ctx context.Context, messages []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	v, e := m.Generate(ctx, messages, opts...)
	if e != nil {
		return nil, e
	}
	return schema.StreamReaderFromArray([]*schema.Message{v}), nil
}
