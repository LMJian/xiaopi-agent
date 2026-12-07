package integration

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/testutil"
)

type completedAppleExchange struct {
	auth.AppleProvider
	finished chan auth.AppleCredential
	release  chan struct{}
}

func (p *completedAppleExchange) Exchange(ctx context.Context, identity, code, nonce string) (auth.AppleCredential, error) {
	credential, err := p.AppleProvider.Exchange(ctx, identity, code, nonce)
	if err != nil {
		return credential, err
	}
	p.finished <- credential
	select {
	case <-p.release:
		return credential, nil
	case <-ctx.Done():
		return auth.AppleCredential{}, ctx.Err()
	}
}

func TestAppleAuthorizationCompletedBeforeRevocationCannotReactivate(t *testing.T) {
	identity, _, _ := setup(t)
	fixture := testutil.NewApple()
	apple, err := auth.NewAppleService(identity, key, fixture.Provider())
	require(t, err)
	subject := "synthetic-before-revocation-" + uuid.NewString()
	initial, err := apple.Login(ctx, appleInput(t, apple, fixture, subject))
	require(t, err)
	gate := &completedAppleExchange{
		AppleProvider: fixture.Provider(),
		finished:      make(chan auth.AppleCredential, 1),
		release:       make(chan struct{}),
	}
	delayed, err := auth.NewAppleService(identity, key, gate)
	require(t, err)
	input := appleInput(t, delayed, fixture, subject)
	result := make(chan error, 1)
	go func() {
		_, err := delayed.Login(ctx, input)
		result <- err
	}()
	var credential auth.AppleCredential
	select {
	case credential = <-gate.finished:
	case err := <-result:
		t.Fatalf("authorization did not finish its exchange: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("authorization did not reach the exchange barrier")
	}
	_, err = apple.HandleNotification(ctx, fixture.Event(subject, "consent-revoked", credential.IssuedAt))
	close(gate.release)
	require(t, err)
	if err = <-result; !errors.Is(err, fault.Unauthorized) {
		t.Fatalf("authorization exchanged before revocation must not reactivate the account: %v", err)
	}
	if count(t, "SELECT count(*) FROM users WHERE id=$1 AND active", initial["user_id"]) != 0 {
		t.Fatal("revoked account was reactivated by an earlier authorization")
	}

	challenge, err := apple.Challenge("login", auth.Principal{})
	require(t, err)
	sameSecond := fixture.GrantClaims(subject, challenge.Nonce, jwt.MapClaims{"iat": credential.IssuedAt})
	sameSecond.ChallengeToken = challenge.ChallengeToken
	_, err = apple.Login(ctx, sameSecond)
	expect(t, err, fault.Unauthorized)

	time.Sleep(time.Until(time.Unix(credential.IssuedAt+1, 0)))
	fresh, err := apple.Login(ctx, appleInput(t, apple, fixture, subject))
	require(t, err)
	if fresh["user_id"] != initial["user_id"] {
		t.Fatal("a later authorization did not recover the same account")
	}
	user, err := identity.Authenticate(ctx, fresh["access_token"].(string))
	require(t, err)
	var before, after []byte
	require(t, pool.QueryRow(ctx, "SELECT refresh_token_ciphertext FROM apple_identities WHERE user_id=$1", user.UserID).Scan(&before))
	challenge, err = apple.Challenge("link", user)
	require(t, err)
	staleBinding := fixture.GrantClaims(subject, challenge.Nonce, jwt.MapClaims{"iat": credential.IssuedAt})
	staleBinding.ChallengeToken = challenge.ChallengeToken
	expect(t, apple.Link(ctx, user, staleBinding), fault.Unauthorized)
	require(t, pool.QueryRow(ctx, "SELECT refresh_token_ciphertext FROM apple_identities WHERE user_id=$1", user.UserID).Scan(&after))
	if !bytes.Equal(before, after) {
		t.Fatal("stale binding replaced the current refresh token")
	}
	challenge, err = apple.Challenge("link", user)
	require(t, err)
	currentBinding := fixture.Grant(subject, challenge.Nonce)
	currentBinding.ChallengeToken = challenge.ChallengeToken
	require(t, apple.Link(ctx, user, currentBinding))
}
