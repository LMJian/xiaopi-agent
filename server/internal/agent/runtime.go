package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/checkpoint"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
	"time"
)

var ErrSuspended = jobs.ErrSuspended
var ErrStale = jobs.ErrStale
var ErrBudget = errors.New("budget exhausted")
var ErrUncertain = errors.New("model result unresolved")

type Runtime struct {
	Pool          *pgxpool.Pool
	Auth          *auth.Service
	Key           []byte
	LeaseDuration time.Duration
	OnTerminal    func(context.Context, pgx.Tx, string, string, string, string) error
}

func New(p *pgxpool.Pool, a *auth.Service, key []byte) *Runtime {
	return &Runtime{Pool: p, Auth: a, Key: key, LeaseDuration: 10 * time.Second}
}

type Spec struct {
	Aggregate, Profile, BudgetID, OriginDevice string
	Deadline                                   time.Time
	MaxSteps                                   int
	MaxCost                                    int64
}
type Lease = jobs.Lease
type Run struct {
	ID      string `json:"run_id"`
	Version int64  `json:"run_version"`
	State   string `json:"state"`
	Reason  string `json:"reason"`
}

func newJob(ctx context.Context, tx pgx.Tx, userID, runID, queue, kind, dedupe string, payload any, deadline time.Time) error {
	v, e := json.Marshal(payload)
	if e != nil {
		return e
	}
	var rid any
	if runID != "" {
		rid = runID
	}
	_, e = tx.Exec(ctx, `INSERT INTO jobs(id,user_id,run_id,queue,kind,dedupe_key,state,payload,deadline) VALUES($1,$2,$3,$4,$5,$6,'queued',$7,$8) ON CONFLICT(user_id,dedupe_key) DO NOTHING`, uuid.NewString(), userID, rid, queue, kind, dedupe, v, deadline)
	return e
}
func (r *Runtime) Create(ctx context.Context, p auth.Principal, s Spec) (string, error) {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return "", e
	}
	defer tx.Rollback(ctx)
	epoch, e := r.Auth.CheckUserTx(ctx, tx, p)
	if e != nil {
		return "", e
	}
	id, e := r.CreateTx(ctx, tx, p.UserID, epoch, s)
	if e != nil {
		return "", e
	}
	return id, tx.Commit(ctx)
}

// CreateTx joins a domain command that already holds user_control for this owner.
func (r *Runtime) CreateTx(ctx context.Context, tx pgx.Tx, userID string, epoch int64, s Spec) (string, error) {
	if s.MaxSteps < 1 || s.MaxSteps > 32 || s.MaxCost < 1 || s.MaxCost > 1_000_000_000_000 || s.Aggregate == "" || len(s.Aggregate) > 128 || s.Profile == "" || len(s.Profile) > 64 || !s.Deadline.After(time.Now()) {
		return "", fault.Invalid
	}
	var e error
	id := uuid.NewString()
	budget := s.BudgetID
	if budget == "" {
		budget = uuid.NewString()
		_, e = tx.Exec(ctx, "INSERT INTO budgets(id,user_id,max_steps,max_cost) VALUES($1,$2,$3,$4)", budget, userID, s.MaxSteps, s.MaxCost)
	} else {
		var ok bool
		e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM budgets b WHERE b.id=$1 AND b.user_id=$2 AND NOT EXISTS(SELECT 1 FROM runs r WHERE r.budget_id=b.id AND r.profile<>$3))", budget, userID, s.Profile).Scan(&ok)
		if e == nil && !ok {
			e = fault.NotFound
		}
	}
	if e != nil {
		return "", e
	}
	var device, version any
	if s.OriginDevice != "" {
		var v int64
		e = tx.QueryRow(ctx, "SELECT registration_version FROM devices WHERE id=$1 AND user_id=$2 AND active", s.OriginDevice, userID).Scan(&v)
		if errors.Is(e, pgx.ErrNoRows) {
			return "", fault.NotFound
		}
		if e != nil {
			return "", e
		}
		device = s.OriginDevice
		version = v
	}
	_, e = tx.Exec(ctx, `INSERT INTO runs(id,user_id,budget_id,aggregate_key,profile,state,auth_epoch,origin_device,device_version,deadline) VALUES($1,$2,$3,$4,$5,'queued',$6,$7,$8,$9)`, id, userID, budget, s.Aggregate, s.Profile, epoch, device, version, s.Deadline)
	if e != nil {
		return "", e
	}
	tag, e := tx.Exec(ctx, "INSERT INTO run_slots(user_id,aggregate_key,run_id) VALUES($1,$2,$3) ON CONFLICT DO NOTHING", userID, s.Aggregate, id)
	if e != nil {
		return "", e
	}
	if tag.RowsAffected() != 1 {
		return "", fault.Conflict
	}
	workClass := "background"
	if s.Profile == "main" {
		workClass = "interactive"
	}
	if e = newJob(ctx, tx, userID, id, "agent", "run", "start:"+id, map[string]any{"work_class": workClass}, s.Deadline); e != nil {
		return "", e
	}
	return id, nil
}
func (r *Runtime) Get(ctx context.Context, p auth.Principal, id string) (Run, error) {
	var v Run
	if p.DeviceID != "" {
		return v, fault.Unauthorized
	}
	e := r.Pool.QueryRow(ctx, "SELECT id::text,version,state,reason FROM runs WHERE id=$1 AND user_id=$2", id, p.UserID).Scan(&v.ID, &v.Version, &v.State, &v.Reason)
	if errors.Is(e, pgx.ErrNoRows) {
		e = fault.NotFound
	}
	return v, e
}
func release(ctx context.Context, tx pgx.Tx, runID string) error {
	_, e := tx.Exec(ctx, "DELETE FROM run_slots WHERE run_id=$1", runID)
	return e
}
func (r *Runtime) Cancel(ctx context.Context, p auth.Principal, id string, expected int64) error {
	return r.CancelWith(ctx, p, id, expected, nil)
}

func (r *Runtime) CancelWith(ctx context.Context, p auth.Principal, id string, expected int64, apply func(pgx.Tx) error) error {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e = r.Auth.CheckUserTx(ctx, tx, p); e != nil {
		return e
	}
	var state string
	var v int64
	e = tx.QueryRow(ctx, "SELECT state,version FROM runs WHERE id=$1 AND user_id=$2", id, p.UserID).Scan(&state, &v)
	if errors.Is(e, pgx.ErrNoRows) {
		return fault.NotFound
	}
	if e != nil {
		return e
	}
	if state == "canceled" {
		return tx.Commit(ctx)
	}
	if state == "succeeded" || state == "failed" || v != expected {
		return fault.Conflict
	}
	if r.OnTerminal != nil {
		if e = r.OnTerminal(ctx, tx, p.UserID, id, "canceled", "user_canceled"); e != nil {
			return e
		}
	}
	if _, e = tx.Exec(ctx, "UPDATE runs SET state='canceled',reason='user_canceled',version=version+1 WHERE id=$1", id); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, "UPDATE jobs SET state='canceled' WHERE run_id=$1 AND state IN ('queued','leased')", id); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, "UPDATE run_waits SET state='canceled' WHERE run_id=$1 AND state IN ('preparing','ready')", id); e != nil {
		return e
	}
	if e = release(ctx, tx, id); e != nil {
		return e
	}
	if apply != nil {
		if e = apply(tx); e != nil {
			return e
		}
	}
	return tx.Commit(ctx)
}

// validRun checks current account/device state and deadline while holding user_control.
func validRun(ctx context.Context, tx pgx.Tx, runID, userID string) (bool, error) {
	var ok bool
	e := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs r JOIN users u ON u.id=r.user_id JOIN user_control c ON c.user_id=r.user_id LEFT JOIN devices d ON d.id=r.origin_device WHERE r.id=$1 AND r.user_id=$2 AND u.active AND r.auth_epoch=c.auth_epoch AND r.deadline>now() AND r.state NOT IN ('succeeded','failed','canceled') AND (r.origin_device IS NULL OR (d.active AND d.registration_version=r.device_version)))`, runID, userID).Scan(&ok)
	return ok, e
}
func (r *Runtime) fence(ctx context.Context, tx pgx.Tx, l Lease) error {
	if _, e := auth.Lock(ctx, tx, l.UserID, true); e != nil {
		return e
	}
	ok, e := validRun(ctx, tx, l.RunID, l.UserID)
	if e != nil {
		return e
	}
	if !ok {
		return ErrStale
	}
	var valid bool
	e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs r JOIN jobs j ON j.id=r.active_job WHERE r.id=$1 AND r.user_id=$2 AND r.state='running' AND r.lease_token=$3 AND j.id=$4 AND j.lease_token=$3 AND j.state='leased' AND j.lease_until>now())`, l.RunID, l.UserID, l.Token, l.JobID).Scan(&valid)
	if e != nil {
		return e
	}
	if !valid {
		return ErrStale
	}
	return nil
}
func (r *Runtime) Claim(ctx context.Context, queue string) (*Lease, error) {
	if queue == "agent-shared" {
		lease, waiting, err := r.claimClass(ctx, "agent", "background")
		if err != nil || waiting {
			return lease, err
		}
		lease, _, err = r.claimClass(ctx, "agent", "interactive")
		return lease, err
	}
	workClass := ""
	switch queue {
	case "agent-interactive":
		queue, workClass = "agent", "interactive"
	case "control":
	default:
		return nil, fault.Invalid
	}
	lease, _, err := r.claimClass(ctx, queue, workClass)
	return lease, err
}

func (r *Runtime) claimClass(ctx context.Context, queue, workClass string) (*Lease, bool, error) {
	rows, e := r.Pool.Query(ctx, `SELECT id::text,user_id::text FROM jobs j WHERE queue=$1 AND ($1='control' OR (SELECT count(*) FROM jobs x WHERE x.user_id=j.user_id AND x.queue='agent' AND x.state='leased' AND x.lease_until>now())<2) AND (state='queued' AND available_at<=now() OR state='leased' AND lease_until<=now()) AND ($2='' OR j.payload->>'work_class'=$2) ORDER BY available_at,id LIMIT 32`, queue, workClass)
	if e != nil {
		return nil, false, e
	}
	type candidate struct{ id, user string }
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if e = rows.Scan(&c.id, &c.user); e != nil {
			rows.Close()
			return nil, false, e
		}
		candidates = append(candidates, c)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, false, e
	}
	for _, c := range candidates {
		l, e := r.claimOne(ctx, c.id, c.user, queue, workClass)
		if e != nil {
			return nil, false, e
		}
		if l != nil {
			return l, true, nil
		}
	}
	return nil, len(candidates) > 0, nil
}
func (r *Runtime) claimOne(ctx context.Context, id, user, queue, workClass string) (*Lease, error) {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback(ctx)
	var active bool
	e = tx.QueryRow(ctx, "SELECT u.active FROM user_control c JOIN users u ON u.id=c.user_id WHERE c.user_id=$1 FOR UPDATE OF c SKIP LOCKED", user).Scan(&active)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var runID *string
	var kind string
	var payload []byte
	var deadline time.Time
	var attempt, max int
	e = tx.QueryRow(ctx, `SELECT run_id::text,kind,payload,deadline,attempt,max_attempts FROM jobs WHERE id=$1 AND ($2='' OR payload->>'work_class'=$2) AND (state='queued' AND available_at<=now() OR state='leased' AND lease_until<=now()) FOR UPDATE SKIP LOCKED`, id, workClass).Scan(&runID, &kind, &payload, &deadline, &attempt, &max)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if !active && !(queue == "control" && kind == "account_erase") {
		_, e = tx.Exec(ctx, "UPDATE jobs SET state='canceled' WHERE id=$1", id)
		if e != nil {
			return nil, e
		}
		return nil, tx.Commit(ctx)
	}
	// A durable SDK root wins over reclaiming the interrupted compute job.
	if runID != nil {
		var pending bool
		if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM run_waits w JOIN checkpoints c ON c.user_id=w.user_id::text AND c.run_id=w.run_id::text AND c.checkpoint_id=w.checkpoint_ref WHERE w.run_id=$1 AND w.state='preparing')`, *runID).Scan(&pending); e != nil {
			return nil, e
		}
		if pending {
			return nil, nil
		}
	}
	invalid := !deadline.After(time.Now()) || attempt >= max
	if runID != nil {
		ok, e := validRun(ctx, tx, *runID, user)
		if e != nil {
			return nil, e
		}
		invalid = invalid || !ok
	}
	if invalid {
		if _, e = tx.Exec(ctx, "UPDATE jobs SET state='failed' WHERE id=$1", id); e != nil {
			return nil, e
		}
		if runID != nil {
			if r.OnTerminal != nil {
				if e = r.OnTerminal(ctx, tx, user, *runID, "failed", "deadline_or_attempts"); e != nil {
					return nil, e
				}
			}
			if _, e = tx.Exec(ctx, "UPDATE runs SET state='failed',reason='deadline_or_attempts',version=version+1 WHERE id=$1 AND state NOT IN ('succeeded','failed','canceled')", *runID); e != nil {
				return nil, e
			}
			if e = release(ctx, tx, *runID); e != nil {
				return nil, e
			}
		}
		return nil, tx.Commit(ctx)
	}
	if queue == "agent" {
		var n int
		if e = tx.QueryRow(ctx, "SELECT count(*) FROM jobs WHERE user_id=$1 AND queue='agent' AND state='leased' AND lease_until>now()", user).Scan(&n); e != nil {
			return nil, e
		}
		if n >= 2 {
			return nil, nil
		}
	}
	l := &Lease{JobID: id, UserID: user, Token: uuid.NewString(), Kind: kind, Payload: payload, Deadline: deadline, Attempt: attempt + 1}
	if runID != nil {
		l.RunID = *runID
		if e = tx.QueryRow(ctx, "SELECT profile FROM runs WHERE id=$1", *runID).Scan(&l.Profile); e != nil {
			return nil, e
		}
	}
	if _, e = tx.Exec(ctx, "UPDATE jobs SET state='leased',attempt=attempt+1,lease_token=$2,lease_until=now()+$3*interval '1 millisecond' WHERE id=$1", id, l.Token, r.LeaseDuration.Milliseconds()); e != nil {
		return nil, e
	}
	if runID != nil {
		if _, e = tx.Exec(ctx, "UPDATE runs SET state='running',version=version+1,lease_token=$2,active_job=$3 WHERE id=$1", *runID, l.Token, id); e != nil {
			return nil, e
		}
	}
	return l, tx.Commit(ctx)
}
func (r *Runtime) Renew(ctx context.Context, l Lease) error {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if l.RunID != "" {
		if e = r.fence(ctx, tx, l); e != nil {
			return e
		}
	} else {
		if _, e = auth.Lock(ctx, tx, l.UserID, l.Kind != "account_erase"); e != nil {
			return e
		}
	}
	tag, e := tx.Exec(ctx, "UPDATE jobs SET lease_until=now()+$3*interval '1 millisecond' WHERE id=$1 AND lease_token=$2 AND state='leased' AND lease_until>now()", l.JobID, l.Token, r.LeaseDuration.Milliseconds())
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return ErrStale
	}
	return tx.Commit(ctx)
}
func (r *Runtime) Finish(ctx context.Context, l Lease, result []byte, runErr error) error {
	return r.FinishWith(ctx, l, result, runErr, nil)
}

// FinishWith commits a domain result and the run terminal state under the same lease fence.
func (r *Runtime) FinishWith(ctx context.Context, l Lease, result []byte, runErr error, apply func(pgx.Tx) error) error {
	if len(result) > 0 && l.RunID != "" {
		codec, err := checkpoint.New(r.Pool, r.Key, l.UserID, l.RunID)
		if err != nil {
			return err
		}
		result, err = codec.Encode("run:result", result)
		if err != nil {
			return err
		}
	}
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if l.RunID != "" {
		if e = r.fence(ctx, tx, l); e != nil {
			return e
		}
	} else {
		if _, e = auth.Lock(ctx, tx, l.UserID, l.Kind != "account_erase"); e != nil {
			return e
		}
	}
	if apply != nil {
		if e = apply(tx); e != nil {
			return e
		}
	}
	tag, e := tx.Exec(ctx, "UPDATE jobs SET state=$3 WHERE id=$1 AND lease_token=$2 AND state='leased' AND lease_until>now()", l.JobID, l.Token, map[bool]string{true: "failed", false: "done"}[runErr != nil])
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return ErrStale
	}
	if l.RunID != "" {
		reason := ""
		if runErr != nil {
			reason = "execution_failed"
			if errors.Is(runErr, ErrBudget) {
				reason = "budget_exhausted"
			}
			if errors.Is(runErr, ErrUncertain) {
				reason = "result_unresolved"
			}
		}
		state := "succeeded"
		if runErr != nil {
			state = "failed"
		}
		if r.OnTerminal != nil {
			if e = r.OnTerminal(ctx, tx, l.UserID, l.RunID, state, reason); e != nil {
				return e
			}
		}
		if _, e = tx.Exec(ctx, "UPDATE runs SET state=$2,version=version+1,reason=$3,result=$4,lease_token=NULL WHERE id=$1", l.RunID, state, reason, result); e != nil {
			return e
		}
		if e = release(ctx, tx, l.RunID); e != nil {
			return e
		}
	}
	return tx.Commit(ctx)
}
func (r *Runtime) Retry(ctx context.Context, l Lease, delay time.Duration) error {
	return r.RetryWith(ctx, l, delay, nil)
}

// RetryWith fences and saves a domain decision in the same transaction as requeueing.
func (r *Runtime) RetryWith(ctx context.Context, l Lease, delay time.Duration, apply func(pgx.Tx) error) error {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if l.RunID != "" {
		if e = r.fence(ctx, tx, l); e != nil {
			return e
		}
	} else {
		if _, e = auth.Lock(ctx, tx, l.UserID, l.Kind != "account_erase"); e != nil {
			return e
		}
	}
	if apply != nil {
		if e = apply(tx); e != nil {
			return e
		}
	}
	tag, e := tx.Exec(ctx, "UPDATE jobs SET state='queued',available_at=now()+$3*interval '1 millisecond',lease_until=NULL WHERE id=$1 AND lease_token=$2 AND state='leased'", l.JobID, l.Token, delay.Milliseconds())
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return ErrStale
	}
	if l.RunID != "" {
		if _, e = tx.Exec(ctx, "UPDATE runs SET state='retry_wait',version=version+1,lease_token=NULL WHERE id=$1", l.RunID); e != nil {
			return e
		}
	}
	return tx.Commit(ctx)
}
func (r *Runtime) PrepareWait(ctx context.Context, l Lease, step, kind string) (string, string, error) {
	if kind != "approval" && kind != "device" && kind != "result" {
		return "", "", fault.Invalid
	}
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return "", "", e
	}
	defer tx.Rollback(ctx)
	if e = r.fence(ctx, tx, l); e != nil {
		return "", "", e
	}
	var id, cp string
	e = tx.QueryRow(ctx, "SELECT id::text,checkpoint_ref FROM run_waits WHERE run_id=$1 AND step_key=$2", l.RunID, step).Scan(&id, &cp)
	if e == nil {
		return id, cp, tx.Commit(ctx)
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return "", "", e
	}
	var n int
	if e = tx.QueryRow(ctx, "SELECT count(*) FROM run_waits WHERE run_id=$1 AND state IN ('preparing','ready')", l.RunID).Scan(&n); e != nil {
		return "", "", e
	}
	if n != 0 {
		return "", "", errors.New("parallel interrupts not supported by this profile")
	}
	id = uuid.NewString()
	cp = "wait:" + id
	_, e = tx.Exec(ctx, "INSERT INTO run_waits(id,user_id,run_id,step_key,state,wait_kind,checkpoint_ref) VALUES($1,$2,$3,$4,'preparing',$5,$6)", id, l.UserID, l.RunID, step, kind, cp)
	if e != nil {
		return "", "", e
	}
	return id, cp, tx.Commit(ctx)
}
func wake(ctx context.Context, tx pgx.Tx, user, run, wait string) error {
	var sid string
	var deadline time.Time
	var state string
	var workClass string
	e := tx.QueryRow(ctx, `SELECT s.id::text,r.deadline,r.state,
 (SELECT j.payload->>'work_class' FROM jobs j WHERE j.user_id=r.user_id AND j.dedupe_key='start:'||r.id::text)
 FROM resume_signals s JOIN run_waits w ON w.id=s.wait_id JOIN runs r ON r.id=w.run_id WHERE w.id=$1 AND w.state='ready' AND NOT s.consumed FOR UPDATE OF s,w,r`, wait).Scan(&sid, &deadline, &state, &workClass)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil
	}
	if e != nil {
		return e
	}
	ok, e := validRun(ctx, tx, run, user)
	if e != nil {
		return e
	}
	if !ok || !(state == "waiting_approval" || state == "waiting_device" || state == "waiting_result") {
		return nil
	}
	if _, e = tx.Exec(ctx, "UPDATE resume_signals SET consumed=true WHERE id=$1", sid); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, "UPDATE run_waits SET state='consumed' WHERE id=$1", wait); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, "UPDATE runs SET state='queued',version=version+1 WHERE id=$1", run); e != nil {
		return e
	}
	payload := map[string]string{"wait_id": wait, "work_class": workClass}
	return newJob(ctx, tx, user, run, "agent", "run", "resume:"+wait, payload, deadline)
}
func (r *Runtime) MarkWaitReady(ctx context.Context, l Lease, wait string) error {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = r.fence(ctx, tx, l); e != nil {
		return e
	}
	var cp, kind string
	e = tx.QueryRow(ctx, "SELECT checkpoint_ref,wait_kind FROM run_waits WHERE id=$1 AND run_id=$2 AND state='preparing' FOR UPDATE", wait, l.RunID).Scan(&cp, &kind)
	if e != nil {
		return e
	}
	var exists bool
	if e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM checkpoints WHERE user_id=$1 AND run_id=$2 AND checkpoint_id=$3)", l.UserID, l.RunID, cp).Scan(&exists); e != nil {
		return e
	}
	if !exists {
		return errors.New("checkpoint not durable")
	}
	if _, e = tx.Exec(ctx, "UPDATE run_waits SET state='ready' WHERE id=$1", wait); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, "UPDATE runs SET state=$2,checkpoint_ref=$3,version=version+1,lease_token=NULL WHERE id=$1", l.RunID, "waiting_"+kind, cp); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, "UPDATE jobs SET state='done' WHERE id=$1 AND lease_token=$2", l.JobID, l.Token); e != nil {
		return e
	}
	if e = wake(ctx, tx, l.UserID, l.RunID, wait); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func (r *Runtime) Signal(ctx context.Context, p auth.Principal, wait, signal, decision string) error {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e = r.Auth.CheckUserTx(ctx, tx, p); e != nil {
		return e
	}
	if e = r.SignalTx(ctx, tx, p.UserID, wait, signal, decision); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

// SignalTx joins a domain decision already serialized by the user's control row.
func (r *Runtime) SignalTx(ctx context.Context, tx pgx.Tx, owner, wait, signal, decision string) error {
	if decision != "approved" && decision != "denied" {
		return fault.Invalid
	}
	if _, e := uuid.Parse(signal); e != nil {
		return fault.Invalid
	}
	body, _ := json.Marshal(map[string]string{"decision": decision})
	hash := sha256.Sum256(body)
	digest := hex.EncodeToString(hash[:])
	var e error
	var run string
	e = tx.QueryRow(ctx, "SELECT run_id::text FROM run_waits WHERE id=$1 AND user_id=$2 FOR UPDATE", wait, owner).Scan(&run)
	if errors.Is(e, pgx.ErrNoRows) {
		return fault.NotFound
	}
	if e != nil {
		return e
	}
	var oldID, oldDigest string
	e = tx.QueryRow(ctx, "SELECT id::text,payload_digest FROM resume_signals WHERE wait_id=$1", wait).Scan(&oldID, &oldDigest)
	if e == nil {
		if oldID != signal || oldDigest != digest {
			return fault.Conflict
		}
		return nil
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return e
	}
	if _, e = tx.Exec(ctx, "INSERT INTO resume_signals(id,user_id,wait_id,payload_digest,payload) VALUES($1,$2,$3,$4,$5)", signal, owner, wait, digest, body); e != nil {
		return e
	}
	if e = wake(ctx, tx, owner, run, wait); e != nil {
		return e
	}
	return nil
}
func (r *Runtime) WaitDecision(ctx context.Context, l Lease, wait string) (string, error) {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return "", e
	}
	defer tx.Rollback(ctx)
	if e = r.fence(ctx, tx, l); e != nil {
		return "", e
	}
	var body []byte
	e = tx.QueryRow(ctx, "SELECT s.payload FROM resume_signals s JOIN run_waits w ON w.id=s.wait_id WHERE w.id=$1 AND w.run_id=$2 AND w.user_id=$3 AND s.consumed AND w.state='consumed'", wait, l.RunID, l.UserID).Scan(&body)
	if e != nil {
		return "", e
	}
	var d map[string]string
	if e = json.Unmarshal(body, &d); e != nil {
		return "", e
	}
	return d["decision"], tx.Commit(ctx)
}

// Recover only handles lost compute leases; it never reissues a side-effect permit.
func (r *Runtime) Recover(ctx context.Context) error {
	rows, e := r.Pool.Query(ctx, `SELECT w.id::text,w.user_id::text,w.run_id::text FROM run_waits w JOIN runs r ON r.id=w.run_id WHERE r.state NOT IN ('succeeded','failed','canceled') AND NOT EXISTS(SELECT 1 FROM jobs j WHERE j.run_id=r.id AND j.state='leased' AND j.lease_until>now()) AND ((w.state='ready' AND EXISTS(SELECT 1 FROM resume_signals s WHERE s.wait_id=w.id AND NOT s.consumed)) OR (w.state='preparing' AND EXISTS(SELECT 1 FROM checkpoints c WHERE c.user_id=w.user_id::text AND c.run_id=w.run_id::text AND c.checkpoint_id=w.checkpoint_ref))) ORDER BY w.id LIMIT 64`)
	if e != nil {
		return e
	}
	var work [][3]string
	for rows.Next() {
		var x [3]string
		if e = rows.Scan(&x[0], &x[1], &x[2]); e != nil {
			rows.Close()
			return e
		}
		work = append(work, x)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	var failures []error
	for _, x := range work {
		if e = r.recoverOne(ctx, x[0], x[1], x[2]); e != nil {
			failures = append(failures, e)
		}
	}
	return errors.Join(failures...)
}
func (r *Runtime) recoverOne(ctx context.Context, id, user, run string) error {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e = auth.Lock(ctx, tx, user, true); e != nil {
		if errors.Is(e, fault.Unauthorized) {
			return nil
		}
		return e
	}
	ok, e := validRun(ctx, tx, run, user)
	if e != nil {
		return e
	}
	if !ok {
		return nil
	}
	var live bool
	if e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM jobs WHERE run_id=$1 AND state='leased' AND lease_until>now())", run).Scan(&live); e != nil {
		return e
	}
	if live {
		return nil
	}
	var state, cp, kind string
	e = tx.QueryRow(ctx, "SELECT state,checkpoint_ref,wait_kind FROM run_waits WHERE id=$1 FOR UPDATE", id).Scan(&state, &cp, &kind)
	if e != nil {
		return e
	}
	if state == "preparing" {
		var exists bool
		if e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM checkpoints WHERE user_id=$1 AND run_id=$2 AND checkpoint_id=$3)", user, run, cp).Scan(&exists); e != nil {
			return e
		}
		if !exists {
			return nil
		}
		if _, e = tx.Exec(ctx, "UPDATE run_waits SET state='ready' WHERE id=$1", id); e != nil {
			return e
		}
		// Shutdown may have requeued the interrupted computation. Retire it
		// before wake can enqueue the single resume job.
		if _, e = tx.Exec(ctx, `UPDATE jobs SET state='done'
			WHERE run_id=$1 AND id=(SELECT active_job FROM runs WHERE id=$1)
			AND (state='queued' OR (state='leased' AND lease_until<=now()))`, run); e != nil {
			return e
		}
		if _, e = tx.Exec(ctx, "UPDATE runs SET state=$2,checkpoint_ref=$3,version=version+1,lease_token=NULL WHERE id=$1", run, "waiting_"+kind, cp); e != nil {
			return e
		}
	}
	if e = wake(ctx, tx, user, run, id); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func (r *Runtime) Sweep(ctx context.Context) error {
	rows, e := r.Pool.Query(ctx, `SELECT r.id::text,r.user_id::text FROM runs r JOIN users u ON u.id=r.user_id LEFT JOIN devices d ON d.id=r.origin_device WHERE r.state NOT IN ('succeeded','failed','canceled') AND (r.deadline<=now() OR NOT u.active OR (r.origin_device IS NOT NULL AND (NOT d.active OR d.registration_version<>r.device_version))) ORDER BY r.deadline LIMIT 64`)
	if e != nil {
		return e
	}
	var ids [][2]string
	for rows.Next() {
		var x [2]string
		if e = rows.Scan(&x[0], &x[1]); e != nil {
			rows.Close()
			return e
		}
		ids = append(ids, x)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	var failures []error
	for _, x := range ids {
		if e = r.sweepOne(ctx, x[0], x[1]); e != nil {
			failures = append(failures, e)
		}
	}
	return errors.Join(failures...)
}
func (r *Runtime) sweepOne(ctx context.Context, run, user string) error {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e = auth.Lock(ctx, tx, user, false); e != nil {
		return e
	}
	// Recheck under user_control, so a stale sweep snapshot cannot cancel a recovered run.
	var expiring bool
	if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM runs r WHERE r.id=$1 AND r.state NOT IN ('succeeded','failed','canceled') AND (r.deadline<=now() OR NOT EXISTS(SELECT 1 FROM users u WHERE u.id=r.user_id AND u.active) OR (r.origin_device IS NOT NULL AND NOT EXISTS(SELECT 1 FROM devices d WHERE d.id=r.origin_device AND d.active AND d.registration_version=r.device_version))))`, run).Scan(&expiring); e != nil {
		return e
	}
	if !expiring {
		return nil
	}
	if r.OnTerminal != nil {
		if e = r.OnTerminal(ctx, tx, user, run, "canceled", "expired_or_revoked"); e != nil {
			return e
		}
	}

	tag, e := tx.Exec(ctx, `UPDATE runs r SET state='canceled',reason='expired_or_revoked',version=version+1 WHERE r.id=$1 AND r.state NOT IN ('succeeded','failed','canceled') AND (r.deadline<=now() OR NOT EXISTS(SELECT 1 FROM users u WHERE u.id=r.user_id AND u.active) OR (r.origin_device IS NOT NULL AND NOT EXISTS(SELECT 1 FROM devices d WHERE d.id=r.origin_device AND d.active AND d.registration_version=r.device_version)))`, run)
	if e != nil {
		return e
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	for _, q := range []string{`UPDATE jobs SET state='canceled' WHERE run_id=$1 AND state IN ('queued','leased')`, `UPDATE run_waits SET state='canceled' WHERE run_id=$1 AND state IN ('preparing','ready')`} {
		if _, e = tx.Exec(ctx, q, run); e != nil {
			return e
		}
	}
	if e = release(ctx, tx, run); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

func (r *Runtime) CheckLease(ctx context.Context, l Lease) error {
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	return r.fence(ctx, tx, l)
}
func (r *Runtime) Description(l Lease) string { return fmt.Sprintf("run %s job %s", l.RunID, l.JobID) }
