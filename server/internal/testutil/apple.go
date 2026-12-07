// Package testutil provides synthetic Apple infrastructure for test binaries.
package testutil

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"personal-agent/server/internal/auth"
)

const AppleAudience = "app.personalagent.ios.bp5264ss8h"

var DataKey = []byte("01234567890123456789012345678901")

type appleGrant struct{ identity, refresh string }

type AppleFixture struct {
	mu        sync.Mutex
	signing   *rsa.PrivateKey
	clientKey *ecdsa.PrivateKey
	client    *auth.AppleClient
	grants    map[string]appleGrant
	refresh   map[string]bool
	offline   bool
	calls     map[string]int
}

var sharedOnce sync.Once
var sharedApple *AppleFixture

func Apple() *AppleFixture {
	sharedOnce.Do(func() { sharedApple = NewApple() })
	return sharedApple
}

func NewApple() *AppleFixture {
	signing, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	clientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	f := &AppleFixture{signing: signing, clientKey: clientKey, grants: make(map[string]appleGrant), refresh: make(map[string]bool), calls: make(map[string]int)}
	f.client, err = auth.NewAppleClient(auth.AppleConfig{TeamID: "SYNTHETIC0", KeyID: "SYNTHKEY01", ClientID: AppleAudience, PrivateKey: clientKey}, f)
	if err != nil {
		panic(err)
	}
	return f
}

func (f *AppleFixture) Provider() auth.AppleProvider { return f.client }

func (f *AppleFixture) Grant(subject, nonce string) auth.AppleLogin {
	return f.GrantClaims(subject, nonce, nil)
}

func (f *AppleFixture) GrantClaims(subject, nonce string, changes jwt.MapClaims) auth.AppleLogin {
	now := time.Now().Unix()
	claims := jwt.MapClaims{"iss": "https://appleid.apple.com", "aud": AppleAudience, "sub": subject, "iat": now, "exp": now + 300, "nonce": nonce, "email": subject, "email_verified": true}
	for key, value := range changes {
		claims[key] = value
	}
	signed := f.Sign(claims)
	code, refresh := uuid.NewString(), "synthetic-refresh-"+uuid.NewString()
	f.mu.Lock()
	f.grants[code] = appleGrant{identity: signed, refresh: refresh}
	f.refresh[refresh] = true
	f.mu.Unlock()
	return auth.AppleLogin{IdentityToken: signed, AuthorizationCode: code}
}

func (f *AppleFixture) Sign(claims jwt.MapClaims) string {
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	token.Header["kid"] = "synthetic-apple-key"
	signed, err := token.SignedString(f.signing)
	if err != nil {
		panic(err)
	}
	return signed
}

func (f *AppleFixture) Event(subject, kind string, at int64) string {
	return f.Sign(jwt.MapClaims{"iss": "https://appleid.apple.com", "aud": AppleAudience, "iat": time.Now().Unix(), "jti": uuid.NewString(), "events": map[string]any{"type": kind, "sub": subject, "event_time": at}})
}

func (f *AppleFixture) SetOffline(offline bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offline = offline
}
func (f *AppleFixture) Calls(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[path]
}

func (f *AppleFixture) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := request.Context().Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[request.URL.Path]++
	if f.offline {
		return nil, fmt.Errorf("synthetic Apple outage")
	}
	if request.URL.Scheme != "https" || request.URL.Host != "appleid.apple.com" {
		return nil, fmt.Errorf("unexpected provider destination")
	}
	if request.URL.Path == "/auth/keys" {
		return appleResponse(200, map[string]any{"keys": []any{map[string]string{"kty": "RSA", "kid": "synthetic-apple-key", "use": "sig", "alg": "RS256", "n": base64.RawURLEncoding.EncodeToString(f.signing.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(f.signing.E)).Bytes())}}}), nil
	}
	if err := request.ParseForm(); err != nil {
		return nil, err
	}
	_, err := jwt.Parse(request.Form.Get("client_secret"), func(*jwt.Token) (any, error) { return &f.clientKey.PublicKey, nil }, jwt.WithValidMethods([]string{"ES256"}), jwt.WithIssuer("SYNTHETIC0"), jwt.WithAudience("https://appleid.apple.com"), jwt.WithSubject(AppleAudience), jwt.WithExpirationRequired())
	if err != nil || request.Form.Get("client_id") != AppleAudience {
		return appleResponse(400, map[string]string{"error": "invalid_client"}), nil
	}
	switch request.URL.Path {
	case "/auth/token":
		grant, found := f.grants[request.Form.Get("code")]
		if !found || request.Form.Get("grant_type") != "authorization_code" {
			return appleResponse(400, map[string]string{"error": "invalid_grant"}), nil
		}
		delete(f.grants, request.Form.Get("code"))
		return appleResponse(200, map[string]string{"id_token": grant.identity, "refresh_token": grant.refresh, "access_token": "synthetic-access"}), nil
	case "/auth/revoke":
		delete(f.refresh, request.Form.Get("token"))
		return appleResponse(200, nil), nil
	default:
		return appleResponse(404, nil), nil
	}
}

func appleResponse(status int, value any) *http.Response {
	body, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}
}

// SignIn exercises current Apple verification and auto-registration for business fixtures.
func SignIn(ctx context.Context, pool *pgxpool.Pool, subject string) (map[string]any, error) {
	service, err := auth.NewAppleService(auth.New(pool), DataKey, Apple().Provider())
	if err != nil {
		return nil, err
	}
	challenge, err := service.Challenge("login", auth.Principal{})
	if err != nil {
		return nil, err
	}
	input := Apple().Grant(subject, challenge.Nonce)
	input.ChallengeToken = challenge.ChallengeToken
	return service.Login(ctx, input)
}

func CreateAccount(ctx context.Context, pool *pgxpool.Pool, subject string) (string, error) {
	session, err := SignIn(ctx, pool, subject)
	if err != nil {
		return "", err
	}
	return session["user_id"].(string), nil
}
