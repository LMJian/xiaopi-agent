package integration

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/testutil"
)

func TestAppleLoginDuringErasureReturnsConflict(t *testing.T) {
	identity, _, _ := setup(t)
	fixture := testutil.NewApple()
	apple, err := auth.NewAppleService(identity, key, fixture.Provider())
	require(t, err)
	subject := "synthetic-erasing-" + uuid.NewString()
	session, err := apple.Login(ctx, appleInput(t, apple, fixture, subject))
	require(t, err)
	principal, err := identity.Authenticate(ctx, session["access_token"].(string))
	require(t, err)
	require(t, identity.DeleteAccount(ctx, principal))
	input := appleInput(t, apple, fixture, subject)

	barrier, err := pool.Begin(ctx)
	require(t, err)
	defer barrier.Rollback(ctx)
	_, err = auth.Lock(ctx, barrier, principal.UserID, false)
	require(t, err)
	erased := make(chan error, 1)
	go func() { erased <- identity.Erase(ctx, principal.UserID) }()
	deadline := time.Now().Add(time.Second)
	for count(t, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
		AND wait_event_type='Lock' AND query LIKE '%FOR UPDATE OF c%'`) < 1 {
		if time.Now().After(deadline) {
			t.Fatal("erasure did not reach the user-control lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	loggedIn := make(chan error, 1)
	go func() {
		_, err := apple.Login(ctx, input)
		loggedIn <- err
	}()
	deadline = time.Now().Add(time.Second)
	for count(t, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
		AND wait_event_type='Lock' AND query LIKE '%FOR UPDATE OF c%'`) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("login did not reach the user-control lock behind erasure")
		}
		time.Sleep(10 * time.Millisecond)
	}
	require(t, barrier.Commit(ctx))
	require(t, <-erased)
	expect(t, <-loggedIn, fault.Conflict)
	if count(t, "SELECT count(*) FROM users WHERE id=$1 AND active", principal.UserID) != 0 {
		t.Fatal("concurrent login revived the erased account")
	}

	fresh, err := apple.Login(ctx, appleInput(t, apple, fixture, subject))
	require(t, err)
	if fresh["user_id"] == principal.UserID {
		t.Fatal("a new authorization reused the erased account")
	}
}
