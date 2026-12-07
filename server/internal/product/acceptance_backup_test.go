package product

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/checkpoint"
)

func TestAcceptanceBackupRestoresPendingCalendarWithoutReplay(t *testing.T) {
	adminURL, tools := os.Getenv("TEST_FIXTURE_ADMIN_DATABASE_URL"), os.Getenv("TEST_FIXTURE_POSTGRES_BIN")
	if adminURL == "" || tools == "" {
		t.Skip("backup requires a disposable database and PostgreSQL tools")
	}
	ctx, s, user, device := fixture(t)
	_, _, doneApproval := acceptanceCalendar(t, ctx, s, user)
	done := acceptanceCommand(t, ctx, s, user, device, doneApproval)
	permit, err := s.StartCommand(ctx, device, done.ID, CommandStart{Operation: done.Operation, Digest: done.Digest})
	check(t, err)
	if permit["granted"] != true {
		t.Fatal("completed fixture did not receive first permit")
	}
	_, err = s.Result(ctx, device, done.ID, CommandResult{Operation: done.Operation, Digest: done.Digest,
		State: "succeeded", Result: Object{"status": "synthetic-write"}, Key: id()})
	check(t, err)
	work(t, ctx, s, "agent-shared", s.Main)
	work(t, ctx, s, "control", s.Publish)

	conversation, pending, approval := acceptanceCalendar(t, ctx, s, user)
	var cp string
	check(t, s.pool.QueryRow(ctx, `SELECT checkpoint_ref FROM run_waits WHERE run_id=$1 AND state='ready'`, pending.RunID).Scan(&cp))
	key := []byte("01234567890123456789012345678901")
	oldStore, err := checkpoint.NewWithProfile(s.pool, key, user.UserID, pending.RunID, mainProfile)
	check(t, err)
	expected, ok, err := oldStore.Get(ctx, cp)
	check(t, err)
	if !ok || len(expected) == 0 {
		t.Fatal("original checkpoint missing")
	}

	first := filepath.Join(t.TempDir(), "app.dump")
	runPostgresTool(t, ctx, tools, "pg_dump", "--format=custom", "--file", first, adminURL)
	data, err := os.ReadFile(first)
	check(t, err)
	restoredFile := filepath.Join(t.TempDir(), "app.restore")
	check(t, os.WriteFile(restoredFile, data, 0600))
	admin, err := pgx.Connect(ctx, adminURL)
	check(t, err)
	dbName := "acceptance_calendar_restore"
	quoted := pgx.Identifier{dbName}.Sanitize()
	_, err = admin.Exec(ctx, "CREATE DATABASE "+quoted)
	check(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE "+quoted)
		_ = admin.Close(context.Background())
	})
	dsn, err := url.Parse(adminURL)
	check(t, err)
	dsn.Path = "/" + dbName
	runPostgresTool(t, ctx, tools, "pg_restore", "--exit-on-error", "--dbname", dsn.String(), restoredFile)
	restored, err := pgxpool.New(ctx, dsn.String())
	check(t, err)
	t.Cleanup(restored.Close)
	store, err := checkpoint.NewWithProfile(restored, key, user.UserID, pending.RunID, mainProfile)
	check(t, err)
	got, ok, err := store.Get(ctx, cp)
	check(t, err)
	if !ok || !bytes.Equal(got, expected) {
		t.Fatal("checkpoint did not survive the backup file and database restore")
	}
	_, err = restored.Exec(ctx, `UPDATE checkpoints SET eino_version='incompatible-fixture' WHERE run_id=$1::text AND checkpoint_id=$2`, pending.RunID, cp)
	check(t, err)
	if _, found, err := store.Get(ctx, cp); err == nil || found {
		t.Fatal("incompatible checkpoint was accepted for recovery")
	}
	_, err = restored.Exec(ctx, `UPDATE checkpoints SET eino_version=$3 WHERE run_id=$1::text AND checkpoint_id=$2`, pending.RunID, cp, checkpoint.EinoVersion)
	check(t, err)

	restoredAuth := auth.New(restored)
	current := New(restored, restoredAuth, agent.New(restored, restoredAuth, key), key)
	current.model, current.push = s.model, nil
	permit, err = current.StartCommand(ctx, device, done.ID, CommandStart{Operation: done.Operation, Digest: done.Digest})
	check(t, err)
	if permit["granted"] != false || permit["state"] != "succeeded" {
		t.Fatalf("restored service granted a completed device write: %#v", permit)
	}
	_, err = current.Decide(ctx, user, approval.ID, Decision{Version: approval.Version, Choice: "deny", Key: id()})
	check(t, err)
	work(t, ctx, current, "agent-shared", current.Main)
	work(t, ctx, current, "control", current.Publish)
	page, err := current.Snapshot(ctx, user, conversation.ID, "", "")
	check(t, err)
	if len(page["messages"].([]Message)) != 2 ||
		acceptanceCount(t, ctx, current, `SELECT count(*) FROM tool_operations WHERE run_id=$1`, pending.RunID) != 1 {
		t.Fatal("restored pending checkpoint did not finish once")
	}
}

func runPostgresTool(t *testing.T, ctx context.Context, tools, binary string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(ctx, filepath.Join(tools, binary), args...)
	if _, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s failed in isolated fixture: %v", binary, err)
	}
}
