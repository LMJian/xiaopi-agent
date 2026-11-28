package checkpoint

import (
	"bytes"
	"context"
	"github.com/jackc/pgx/v5/pgxpool"
	"os"
	"testing"
)

func TestPostgresIsolationAndIntegrity(t *testing.T) {
	uri := os.Getenv("TEST_DATABASE_URL")
	if uri == "" {
		t.Skip("requires isolated PostgreSQL; exercised by scripts/check-m0.py")
	}
	ctx := context.Background()
	pool, e := pgxpool.New(ctx, uri)
	if e != nil {
		t.Fatal(e)
	}
	defer pool.Close()
	key := bytes.Repeat([]byte{11}, 32)
	a, e := New(pool, key, "user-a", "integrity-run")
	if e != nil {
		t.Fatal(e)
	}
	clear := []byte("synthetic-private-checkpoint")
	if e = a.Set(ctx, "point", clear); e != nil {
		t.Fatal(e)
	}
	got, found, e := a.Get(ctx, "point")
	if e != nil || !found || !bytes.Equal(got, clear) {
		t.Fatal("checkpoint not recoverable", e)
	}
	other, _ := New(pool, key, "user-b", "integrity-run")
	if _, found, e = other.Get(ctx, "point"); e != nil || found {
		t.Fatal("cross-user access")
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, found, err := a.Get(canceled, "point"); err == nil || found {
		t.Fatal("query failure treated as an empty successful lookup")
	}
	wrong, _ := New(pool, bytes.Repeat([]byte{12}, 32), "user-a", "integrity-run")
	if _, _, e = wrong.Get(ctx, "point"); e == nil {
		t.Fatal("wrong key accepted")
	}
	var raw []byte
	if e = pool.QueryRow(ctx, "SELECT encrypted_payload FROM checkpoints WHERE user_id='user-a'").Scan(&raw); e != nil {
		t.Fatal(e)
	}
	if bytes.Contains(raw, clear) {
		t.Fatal("plaintext stored")
	}
	if e = a.Set(ctx, "large", make([]byte, MaxBytes+1)); e == nil {
		t.Fatal("oversize accepted")
	}
	if _, e = pool.Exec(ctx, "UPDATE checkpoints SET eino_version='incompatible' WHERE user_id='user-a'"); e != nil {
		t.Fatal(e)
	}
	if _, _, e = a.Get(ctx, "point"); e == nil {
		t.Fatal("incompatible checkpoint accepted")
	}
	if _, e = pool.Exec(ctx, "UPDATE checkpoints SET eino_version=$1,encrypted_payload=decode('00','hex') WHERE user_id='user-a'", EinoVersion); e != nil {
		t.Fatal(e)
	}
	if _, _, e = a.Get(ctx, "point"); e == nil {
		t.Fatal("corrupt checkpoint accepted")
	}
}
