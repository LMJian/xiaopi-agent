package agent

import (
	"context"
	"personal-agent/server/internal/checkpoint"
)

// FencedStore is for business Runtime execution; the original Store remains useful for isolated experiments.
type FencedStore struct {
	Runtime *Runtime
	Lease   Lease
}

func (s *FencedStore) Get(ctx context.Context, id string) ([]byte, bool, error) {
	if e := s.Runtime.CheckLease(ctx, s.Lease); e != nil {
		return nil, false, e
	}
	store, e := checkpoint.NewWithProfile(s.Runtime.Pool, s.Runtime.Key, s.Lease.UserID, s.Lease.RunID, s.Lease.Profile)
	if e != nil {
		return nil, false, e
	}
	return store.Get(ctx, id)
}
func (s *FencedStore) Set(ctx context.Context, id string, value []byte) error {
	tx, e := s.Runtime.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if e = s.Runtime.fence(ctx, tx, s.Lease); e != nil {
		return e
	}
	store, e := checkpoint.NewWithProfile(s.Runtime.Pool, s.Runtime.Key, s.Lease.UserID, s.Lease.RunID, s.Lease.Profile)
	if e != nil {
		return e
	}
	if e = store.SetTx(ctx, tx, id, value); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
