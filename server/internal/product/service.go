package product

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/checkpoint"
	"personal-agent/server/internal/fault"
)

type Service struct {
	pool    *pgxpool.Pool
	auth    *auth.Service
	runtime *agent.Runtime
	key     []byte
	model   *provider
	push    *pushClient
}

func New(pool *pgxpool.Pool, identity *auth.Service, runtime *agent.Runtime, key []byte) *Service {
	service := &Service{pool: pool, auth: identity, runtime: runtime, key: key, model: configuredProvider(), push: configuredPush()}
	runtime.OnTerminal = service.recordRunTerminal
	identity.BeforeInvalidRuns = service.recordIdentityRevoked
	return service
}

type Object = map[string]any
type Session = auth.Principal

func withTx[T any](ctx context.Context, pool *pgxpool.Pool, act func(pgx.Tx) (T, error)) (T, error) {
	var empty T
	tx, err := pool.Begin(ctx)
	if err != nil {
		return empty, err
	}
	defer tx.Rollback(ctx)
	value, err := act(tx)
	if err != nil {
		return empty, err
	}
	if err = tx.Commit(ctx); err != nil {
		return empty, err
	}
	return value, nil
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return fault.NotFound
	}
	return err
}

func isID(value string) bool { _, err := uuid.Parse(value); return len(value) == 36 && err == nil }
func id() string             { return uuid.NewString() }

func digest(value any) []byte {
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(data)
	return sum[:]
}

func (s *Service) seal(owner, scope, field string, plain []byte) ([]byte, error) {
	store, err := checkpoint.New(s.pool, s.key, owner, scope)
	if err != nil {
		return nil, err
	}
	return store.Encode(field, plain)
}
func (s *Service) open(owner, scope, field string, encrypted []byte) ([]byte, error) {
	store, err := checkpoint.New(s.pool, s.key, owner, scope)
	if err != nil {
		return nil, err
	}
	return store.Decode(field, encrypted)
}

func addEvent(ctx context.Context, tx pgx.Tx, owner, conversation, kind string, payload Object) (int64, error) {
	var seq int64
	err := tx.QueryRow(ctx, `UPDATE conversations SET event_seq=event_seq+1 WHERE user_id=$1 AND id=$2 RETURNING event_seq`, owner, conversation).Scan(&seq)
	if err != nil {
		return 0, notFound(err)
	}
	_, err = tx.Exec(ctx, `INSERT INTO conversation_events(user_id,conversation_id,seq,kind,payload)
        VALUES($1,$2,$3,$4,$5)`, owner, conversation, seq, kind, payload)
	return seq, err
}

func job(ctx context.Context, tx pgx.Tx, owner, kind, key string, payload Object, deadline time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO jobs(id,user_id,queue,kind,dedupe_key,state,payload,deadline)
        VALUES($1,$2,'control',$3,$4,'queued',$5,$6) ON CONFLICT(user_id,dedupe_key) DO NOTHING`, id(), owner, kind, key, payload, deadline)
	return err
}

func commandReplay(ctx context.Context, tx pgx.Tx, owner, scope, key string, body any) (Object, bool, error) {
	var previous, encoded []byte
	err := tx.QueryRow(ctx, `SELECT digest,response FROM product_commands WHERE user_id=$1 AND scope=$2 AND key=$3`, owner, scope, key).Scan(&previous, &encoded)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !bytes.Equal(previous, digest(body)) {
		return nil, false, fault.Conflict
	}
	var out Object
	if err = json.Unmarshal(encoded, &out); err != nil {
		return nil, false, err
	}
	return out, true, nil
}
func saveCommand(ctx context.Context, tx pgx.Tx, owner, scope, key string, body any, response Object) error {
	_, err := tx.Exec(ctx, `INSERT INTO product_commands(user_id,scope,key,digest,response) VALUES($1,$2,$3,$4,$5)`, owner, scope, key, digest(body), response)
	return err
}
