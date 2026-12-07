package integration

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/testutil"
)

func appleInput(t *testing.T, service *auth.AppleService, fixture *testutil.AppleFixture, subject string) auth.AppleLogin {
	t.Helper()
	challenge, err := service.Challenge("login", auth.Principal{})
	require(t, err)
	input := fixture.Grant(subject, challenge.Nonce)
	input.ChallengeToken = challenge.ChallengeToken
	return input
}

func TestAppleAuthenticationBoundariesAndConcurrentRegistration(t *testing.T) {
	a, _, _ := setup(t)
	fixture := testutil.NewApple()
	apple, err := auth.NewAppleService(a, key, fixture.Provider())
	require(t, err)
	subject := "synthetic-apple-" + uuid.NewString()
	changes := []jwt.MapClaims{
		{"iss": "https://invalid.example.invalid"}, {"aud": "another.app"},
		{"exp": time.Now().Unix() - 1}, {"nonce": "unrelated"}, {"sub": ""}, {"iat": time.Now().Unix() + 60},
	}
	for _, patch := range changes {
		challenge, e := apple.Challenge("login", auth.Principal{})
		require(t, e)
		input := fixture.GrantClaims(subject, challenge.Nonce, patch)
		input.ChallengeToken = challenge.ChallengeToken
		_, e = apple.Login(ctx, input)
		expect(t, e, fault.Unauthorized)
	}
	_, err = apple.Login(ctx, appleInput(t, apple, testutil.NewApple(), subject))
	expect(t, err, fault.Unauthorized)
	if fixture.Calls("/auth/token") != 0 {
		t.Fatal("invalid identity reached token exchange")
	}
	input := appleInput(t, apple, fixture, subject)
	tampered := input
	tampered.ChallengeToken += "x"
	_, err = apple.Login(ctx, tampered)
	expect(t, err, fault.Unauthorized)
	session, err := apple.Login(ctx, input)
	require(t, err)
	_, err = apple.Login(ctx, input)
	expect(t, err, fault.Unauthorized)
	userID := session["user_id"].(string)
	var encrypted []byte
	require(t, pool.QueryRow(ctx, "SELECT refresh_token_ciphertext FROM apple_identities WHERE user_id=$1", userID).Scan(&encrypted))
	if len(encrypted) == 0 || bytes.Contains(encrypted, []byte("synthetic-refresh")) {
		t.Fatal("refresh token is not encrypted")
	}

	var wg sync.WaitGroup
	results := make(chan map[string]any, 4)
	failures := make(chan error, 4)
	for i := 0; i < 4; i++ {
		grant := appleInput(t, apple, fixture, subject)
		wg.Add(1)
		go func() {
			defer wg.Done()
			session, e := apple.Login(ctx, grant)
			results <- session
			failures <- e
		}()
	}
	wg.Wait()
	close(results)
	close(failures)
	for e := range failures {
		require(t, e)
	}
	for result := range results {
		if result["user_id"] != userID {
			t.Fatal("concurrent authorization created another account")
		}
	}
	if count(t, "SELECT count(*) FROM apple_identities WHERE subject=$1", subject) != 1 {
		t.Fatal("identity uniqueness failed")
	}
}

func TestAppleUpstreamFailurePreservesIdentity(t *testing.T) {
	a, _, _ := setup(t)
	fixture := testutil.NewApple()
	apple, err := auth.NewAppleService(a, key, fixture.Provider())
	require(t, err)
	subject := "synthetic-unavailable-" + uuid.NewString()
	input := appleInput(t, apple, fixture, subject)
	fixture.SetOffline(true)
	for i := 0; i < 2; i++ {
		_, err = apple.Login(ctx, input)
		status, _, _ := fault.Public(err)
		if err == nil || status != 503 {
			t.Fatalf("JWKS outage must remain unavailable, got %v", err)
		}
	}
	if fixture.Calls("/auth/keys") != 1 || fixture.Calls("/auth/token") != 0 ||
		count(t, "SELECT count(*) FROM apple_identities WHERE subject=$1", subject) != 0 {
		t.Fatal("JWKS outage retried or mutated account state")
	}

	ready := testutil.NewApple()
	apple, err = auth.NewAppleService(a, key, ready.Provider())
	require(t, err)
	session, err := apple.Login(ctx, appleInput(t, apple, ready, subject))
	require(t, err)
	userID := session["user_id"].(string)
	var before, after []byte
	require(t, pool.QueryRow(ctx, "SELECT refresh_token_ciphertext FROM apple_identities WHERE user_id=$1", userID).Scan(&before))
	calls := ready.Calls("/auth/token")
	ready.SetOffline(true)
	_, err = apple.Login(ctx, appleInput(t, apple, ready, subject))
	status, _, _ := fault.Public(err)
	if err == nil || status != 503 || ready.Calls("/auth/token") != calls+1 {
		t.Fatal("token exchange outage must return an error without retrying")
	}
	require(t, pool.QueryRow(ctx, "SELECT refresh_token_ciphertext FROM apple_identities WHERE user_id=$1", userID).Scan(&after))
	if !bytes.Equal(before, after) {
		t.Fatal("an upstream error changed the stored authorization")
	}
	_, err = a.Authenticate(ctx, session["access_token"].(string))
	require(t, err)
	ready.SetOffline(false)
	recovered, err := apple.Login(ctx, appleInput(t, apple, ready, subject))
	require(t, err)
	if recovered["user_id"] != userID {
		t.Fatal("fresh authorization after an outage lost the account")
	}
}

func TestAppleLinkRequiresCurrentAccountAndDoesNotMerge(t *testing.T) {
	a, r, owner := setup(t)
	fixture := testutil.NewApple()
	apple, err := auth.NewAppleService(a, key, fixture.Provider())
	require(t, err)
	raw := "usr_" + uuid.NewString()
	target := uuid.NewString()
	sql(t, "INSERT INTO users(id) VALUES($1)", target)
	sql(t, "INSERT INTO user_control(user_id) VALUES($1)", target)
	sql(t, "INSERT INTO sessions(token_hash,user_id,expires_at) VALUES($1,$2,now()+interval '1 hour')", auth.Digest(raw), target)
	account, err := a.Authenticate(ctx, raw)
	require(t, err)
	run := create(t, r, account, spec("apple-link"))
	var ownedSubject string
	require(t, pool.QueryRow(ctx, "SELECT subject FROM apple_identities WHERE user_id=$1", owner.UserID).Scan(&ownedSubject))
	challenge, err := apple.Challenge("link", account)
	require(t, err)
	grant := fixture.Grant(ownedSubject, challenge.Nonce)
	grant.ChallengeToken = challenge.ChallengeToken
	expect(t, apple.Link(ctx, account, grant), fault.Conflict)
	subject := "synthetic-linked-" + uuid.NewString()
	challenge, err = apple.Challenge("link", account)
	require(t, err)
	grant = fixture.Grant(subject, challenge.Nonce)
	grant.ChallengeToken = challenge.ChallengeToken
	expect(t, apple.Link(ctx, owner, grant), fault.Unauthorized)
	require(t, apple.Link(ctx, account, grant))
	profile, err := apple.Account(ctx, account)
	require(t, err)
	if profile["apple_user_id"].(*string) == nil || *profile["apple_user_id"].(*string) != subject {
		t.Fatal("missing Apple account binding")
	}
	if count(t, "SELECT count(*) FROM runs WHERE id=$1 AND user_id=$2", run, target) != 1 {
		t.Fatal("binding moved business data")
	}
	login, err := apple.Login(ctx, appleInput(t, apple, fixture, subject))
	require(t, err)
	if login["user_id"] != target {
		t.Fatal("binding did not retain the user")
	}
}

func TestAppleRevocationNotificationsAndErasure(t *testing.T) {
	a, _, _ := setup(t)
	fixture := testutil.NewApple()
	apple, err := auth.NewAppleService(a, key, fixture.Provider())
	require(t, err)
	subject := "synthetic-revocation-" + uuid.NewString()
	session, err := apple.Login(ctx, appleInput(t, apple, fixture, subject))
	require(t, err)
	original := session["user_id"].(string)
	user, err := a.Authenticate(ctx, session["access_token"].(string))
	require(t, err)
	at := time.Now().Unix()
	event := fixture.Event(subject, "consent-revoked", at)
	affected, err := apple.HandleNotification(ctx, event)
	require(t, err)
	if affected != original {
		t.Fatal("revocation affected another account")
	}
	_, err = a.Authenticate(ctx, session["access_token"].(string))
	expect(t, err, fault.Unauthorized)
	time.Sleep(time.Until(time.Unix(at+1, 0)))
	session, err = apple.Login(ctx, appleInput(t, apple, fixture, subject))
	require(t, err)
	if session["user_id"] != original {
		t.Fatal("fresh consent lost the account")
	}
	affected, err = apple.HandleNotification(ctx, event)
	require(t, err)
	if affected != "" {
		t.Fatal("duplicate notification revoked fresh consent")
	}
	user, err = a.Authenticate(ctx, session["access_token"].(string))
	require(t, err)
	require(t, a.DeleteAccount(ctx, user))
	_, err = apple.Login(ctx, appleInput(t, apple, fixture, subject))
	expect(t, err, fault.Conflict)
	fixture.SetOffline(true)
	if apple.RevokeForErasure(context.Background(), original) == nil {
		t.Fatal("provider outage was accepted as erasure")
	}
	if count(t, "SELECT count(*) FROM apple_identities WHERE user_id=$1 AND refresh_token_ciphertext IS NOT NULL", original) != 1 {
		t.Fatal("revocation failure lost the credential")
	}
	fixture.SetOffline(false)
	require(t, apple.RevokeForErasure(ctx, original))
	require(t, a.Erase(ctx, original))
	if count(t, "SELECT count(*) FROM apple_identities WHERE user_id=$1", original) != 0 {
		t.Fatal("erasure retained the identity")
	}
	session, err = apple.Login(ctx, appleInput(t, apple, fixture, subject))
	require(t, err)
	if session["user_id"] == original {
		t.Fatal("erased user was resurrected")
	}
	_, err = apple.HandleNotification(ctx, fixture.Event(subject, "account-deleted", time.Now().Unix()))
	require(t, err)
	_, err = a.Authenticate(ctx, session["access_token"].(string))
	expect(t, err, fault.Unauthorized)
}

func TestAppleNotificationCannotReopenDeletingAccount(t *testing.T) {
	a, _, _ := setup(t)
	fixture := testutil.NewApple()
	apple, err := auth.NewAppleService(a, key, fixture.Provider())
	require(t, err)
	subject := "synthetic-deleting-" + uuid.NewString()
	session, err := apple.Login(ctx, appleInput(t, apple, fixture, subject))
	require(t, err)
	userID := session["user_id"].(string)
	barrier, err := pool.Begin(ctx)
	require(t, err)
	defer barrier.Rollback(ctx)
	var epoch int64
	require(t, barrier.QueryRow(ctx, "SELECT auth_epoch FROM user_control WHERE user_id=$1 FOR UPDATE", userID).Scan(&epoch))
	done := make(chan error, 1)
	go func() {
		_, e := apple.HandleNotification(ctx, fixture.Event(subject, "consent-revoked", time.Now().Unix()))
		done <- e
	}()
	deadline := time.Now().Add(2 * time.Second)
	for count(t, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE '%FOR UPDATE OF c%'`) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("notification did not reach user-control lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Reproduce a deletion committed while the notification waits for this same lock.
	_, err = barrier.Exec(ctx, "UPDATE apple_identities SET state='deleting' WHERE user_id=$1", userID)
	require(t, err)
	_, err = barrier.Exec(ctx, "UPDATE users SET active=false WHERE id=$1", userID)
	require(t, err)
	require(t, barrier.Commit(ctx))
	require(t, <-done)
	var state string
	require(t, pool.QueryRow(ctx, "SELECT state FROM apple_identities WHERE user_id=$1", userID).Scan(&state))
	if state != "deleting" {
		t.Fatal("notification reopened an account pending deletion")
	}
	_, err = apple.Login(ctx, appleInput(t, apple, fixture, subject))
	expect(t, err, fault.Conflict)
}

func TestAppleSameSecondDeletionAndCipherScope(t *testing.T) {
	a, _, _ := setup(t)
	fixture := testutil.NewApple()
	apple, err := auth.NewAppleService(a, key, fixture.Provider())
	require(t, err)
	subject := "synthetic-event-priority-" + uuid.NewString()
	session, err := apple.Login(ctx, appleInput(t, apple, fixture, subject))
	require(t, err)
	at := time.Now().Unix()
	_, err = apple.HandleNotification(ctx, fixture.Event(subject, "consent-revoked", at))
	require(t, err)
	_, err = apple.HandleNotification(ctx, fixture.Event(subject, "account-deleted", at))
	require(t, err)
	if count(t, "SELECT count(*) FROM apple_identities WHERE user_id=$1 AND state='deleting'", session["user_id"]) != 1 {
		t.Fatal("same-second account deletion lost priority over consent revocation")
	}
	_, err = a.Authenticate(ctx, session["access_token"].(string))
	expect(t, err, fault.Unauthorized)

	first, err := apple.Login(ctx, appleInput(t, apple, fixture, "synthetic-cipher-a-"+uuid.NewString()))
	require(t, err)
	second, err := apple.Login(ctx, appleInput(t, apple, fixture, "synthetic-cipher-b-"+uuid.NewString()))
	require(t, err)
	user, err := a.Authenticate(ctx, first["access_token"].(string))
	require(t, err)
	require(t, a.DeleteAccount(ctx, user))
	sql(t, `UPDATE apple_identities SET refresh_token_ciphertext=(SELECT refresh_token_ciphertext FROM apple_identities WHERE user_id=$2) WHERE user_id=$1`, user.UserID, second["user_id"])
	calls := fixture.Calls("/auth/revoke")
	if apple.RevokeForErasure(ctx, user.UserID) == nil {
		t.Fatal("another account's ciphertext was accepted")
	}
	if fixture.Calls("/auth/revoke") != calls {
		t.Fatal("another account's token reached Apple")
	}
}
