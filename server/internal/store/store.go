package store

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const SchemaVersion = 13

//go:embed migrations/*.sql
var migrations embed.FS

type migration struct {
	name, sql, checksum string
}

var migrationManifest = sync.OnceValues(func() ([]migration, error) {
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	if len(entries) != SchemaVersion {
		return nil, fmt.Errorf("embedded migration count does not match schema version")
	}
	result := make([]migration, 0, len(entries))
	for _, entry := range entries {
		body, err := migrations.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(body)
		result = append(result, migration{name: entry.Name(), sql: string(body), checksum: hex.EncodeToString(digest[:])})
	}
	return result, nil
})

func Open(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid database configuration")
	}
	cfg.MaxConns = 4
	cfg.MinConns = 0
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "2000"
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "10000"
	cfg.ConnConfig.ConnectTimeout = 2 * time.Second
	return pgxpool.NewWithConfig(ctx, cfg)
}
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	entries, err := migrationManifest()
	if err != nil {
		return err
	}
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err = conn.Exec(ctx, "SELECT pg_advisory_lock(731902110)"); err != nil {
		return err
	}
	defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock(731902110)")
	if _, err = conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (name text PRIMARY KEY, checksum text NOT NULL, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	for _, entry := range entries {
		var saved string
		err = conn.QueryRow(ctx, "SELECT checksum FROM schema_migrations WHERE name=$1", entry.name).Scan(&saved)
		if err == nil {
			if saved != entry.checksum {
				return fmt.Errorf("migration checksum changed: %s", entry.name)
			}
			continue
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		tx, err := conn.Begin(ctx)
		if err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, entry.sql); err == nil {
			_, err = tx.Exec(ctx, "INSERT INTO schema_migrations(name,checksum) VALUES($1,$2)", entry.name, entry.checksum)
		}
		if err != nil {
			tx.Rollback(ctx)
			return err
		}
		if err = tx.Commit(ctx); err != nil {
			return err
		}
	}
	return nil
}
func Ready(ctx context.Context, pool *pgxpool.Pool) error {
	expected, err := migrationManifest()
	if err != nil {
		return err
	}
	rows, err := pool.Query(ctx, "SELECT name,checksum FROM schema_migrations ORDER BY name COLLATE \"C\" LIMIT $1", len(expected)+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var name, checksum string
		if err := rows.Scan(&name, &checksum); err != nil {
			return err
		}
		if count >= len(expected) || name != expected[count].name || checksum != expected[count].checksum {
			return fmt.Errorf("schema migrations do not match the current binary")
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if count != len(expected) {
		return fmt.Errorf("schema not migrated")
	}
	return nil
}
