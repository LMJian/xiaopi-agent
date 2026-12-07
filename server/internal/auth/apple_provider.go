package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"personal-agent/server/internal/fault"
)

const appleIssuer = "https://appleid.apple.com"
const appleResponseLimit = 64 * 1024

type AppleCredential struct {
	Subject      string
	Email        *string
	RefreshToken string
	IssuedAt     int64
}

type AppleEvent struct {
	Type      string `json:"type"`
	Subject   string `json:"sub"`
	EventTime int64  `json:"event_time"`
}

// AppleProvider is supplied by the application. Production uses Apple's fixed HTTPS endpoints.
type AppleProvider interface {
	Exchange(context.Context, string, string, string) (AppleCredential, error)
	Notification(context.Context, string) (AppleEvent, error)
	Revoke(context.Context, string) error
}

type AppleConfig struct {
	TeamID, ClientID, KeyID string
	PrivateKey              *ecdsa.PrivateKey
}

func AppleConfigFromEnvironment() (AppleConfig, error) {
	cfg := AppleConfig{TeamID: os.Getenv("APPLE_TEAM_ID"), ClientID: os.Getenv("APPLE_CLIENT_ID"), KeyID: os.Getenv("APPLE_KEY_ID")}
	body, err := os.ReadFile(os.Getenv("APPLE_PRIVATE_KEY_FILE"))
	if err != nil || len(body) > 16*1024 {
		return cfg, errors.New("APPLE_PRIVATE_KEY_FILE must contain a readable Apple signing key")
	}
	block, _ := pem.Decode(body)
	if block == nil {
		return cfg, errors.New("invalid Apple private key PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return cfg, errors.New("invalid Apple private key")
	}
	cfg.PrivateKey, _ = key.(*ecdsa.PrivateKey)
	return cfg, cfg.validate()
}

func (c AppleConfig) validate() error {
	if len(c.TeamID) != 10 || len(c.KeyID) != 10 || c.ClientID == "" || len(c.ClientID) > 255 ||
		c.PrivateKey == nil || c.PrivateKey.Curve.Params().Name != "P-256" {
		return errors.New("valid APPLE_TEAM_ID, APPLE_CLIENT_ID, APPLE_KEY_ID and P-256 private key are required")
	}
	return nil
}

type AppleClient struct {
	config AppleConfig
	http   *http.Client
	mu     sync.Mutex
	keys   map[string]*rsa.PublicKey
	loaded time.Time
	tried  time.Time
}

func NewAppleClient(config AppleConfig, transport http.RoundTripper) (*AppleClient, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	return &AppleClient{config: config, http: &http.Client{Transport: transport, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

type appleClaims struct {
	jwt.RegisteredClaims
	Nonce         string          `json:"nonce"`
	Email         string          `json:"email"`
	EmailVerified json.RawMessage `json:"email_verified"`
	Events        AppleEvent      `json:"events"`
}

func (a *AppleClient) parse(ctx context.Context, raw string, identity bool) (*appleClaims, error) {
	if len(raw) == 0 || len(raw) > 8192 {
		return nil, fault.Unauthorized
	}
	claims := &appleClaims{}
	options := []jwt.ParserOption{jwt.WithValidMethods([]string{"RS256"}), jwt.WithIssuer(appleIssuer),
		jwt.WithAudience(a.config.ClientID), jwt.WithIssuedAt()}
	if identity {
		options = append(options, jwt.WithExpirationRequired())
	}
	var keyError error
	_, err := jwt.ParseWithClaims(raw, claims, func(t *jwt.Token) (any, error) {
		kid, ok := t.Header["kid"].(string)
		if !ok || kid == "" || len(kid) > 128 {
			return nil, fault.Unauthorized
		}
		key, err := a.publicKey(ctx, kid)
		keyError = err
		return key, err
	}, options...)
	if keyError != nil {
		return nil, keyError
	}
	if err != nil || claims.IssuedAt == nil || claims.IssuedAt.Time.After(time.Now()) {
		return nil, fault.Unauthorized
	}
	if identity && (claims.Subject == "" || len(claims.Subject) > 255) {
		return nil, fault.Unauthorized
	}
	return claims, nil
}

func (a *AppleClient) publicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if key := a.keys[kid]; key != nil && time.Since(a.loaded) < time.Hour {
		return key, nil
	}
	if time.Since(a.tried) < time.Minute {
		if a.loaded.Before(a.tried) {
			return nil, appleUnavailable
		}
		return nil, fault.Unauthorized
	}
	a.tried = time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, appleIssuer+"/auth/keys", nil)
	if err != nil {
		return nil, appleUnavailable
	}
	response, err := a.http.Do(req)
	if err != nil {
		return nil, appleUnavailable
	}
	defer response.Body.Close()
	var document struct {
		Keys []struct{ Kty, Kid, Use, Alg, N, E string }
	}
	if response.StatusCode != 200 || readAppleJSON(response.Body, &document) != nil || len(document.Keys) > 16 {
		return nil, appleUnavailable
	}
	keys := make(map[string]*rsa.PublicKey)
	for _, key := range document.Keys {
		if key.Kty != "RSA" || key.Alg != "RS256" || key.Use != "sig" || key.Kid == "" || len(key.Kid) > 128 {
			return nil, appleUnavailable
		}
		n, nerr := base64.RawURLEncoding.DecodeString(key.N)
		e, eerr := base64.RawURLEncoding.DecodeString(key.E)
		modulus := new(big.Int).SetBytes(n)
		exponent := new(big.Int).SetBytes(e)
		if nerr != nil || eerr != nil || modulus.BitLen() < 2048 || modulus.BitLen() > 4096 ||
			!exponent.IsInt64() || exponent.Int64() < 3 || exponent.Int64() > 2147483647 || exponent.Bit(0) == 0 || keys[key.Kid] != nil {
			return nil, appleUnavailable
		}
		keys[key.Kid] = &rsa.PublicKey{N: modulus, E: int(exponent.Int64())}
	}
	a.keys, a.loaded = keys, time.Now()
	key := keys[kid]
	if key == nil {
		return nil, fault.Unauthorized
	}
	return key, nil
}

func readAppleJSON(reader io.Reader, target any) error {
	body, err := io.ReadAll(io.LimitReader(reader, appleResponseLimit+1))
	if err != nil || len(body) > appleResponseLimit {
		return appleUnavailable
	}
	return json.Unmarshal(body, target)
}

func (a *AppleClient) clientSecret() (string, error) {
	now := time.Now()
	claims := jwt.RegisteredClaims{Issuer: a.config.TeamID, Subject: a.config.ClientID,
		Audience: jwt.ClaimStrings{appleIssuer}, IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute))}
	token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	token.Header["kid"] = a.config.KeyID
	return token.SignedString(a.config.PrivateKey)
}

func (a *AppleClient) post(ctx context.Context, path string, fields url.Values) (*http.Response, error) {
	secret, err := a.clientSecret()
	if err != nil {
		return nil, appleUnavailable
	}
	fields.Set("client_id", a.config.ClientID)
	fields.Set("client_secret", secret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, appleIssuer+path, strings.NewReader(fields.Encode()))
	if err != nil {
		return nil, appleUnavailable
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := a.http.Do(req)
	if err != nil {
		return nil, appleUnavailable
	}
	return response, nil
}

func (a *AppleClient) Exchange(ctx context.Context, identity, code, nonce string) (AppleCredential, error) {
	var result AppleCredential
	claims, err := a.parse(ctx, identity, true)
	if err != nil {
		return result, err
	}
	if claims.Nonce != nonce || nonce == "" || len(code) == 0 || len(code) > 8192 {
		return result, fault.Unauthorized
	}
	response, err := a.post(ctx, "/auth/token", url.Values{"grant_type": {"authorization_code"}, "code": {code}})
	if err != nil {
		return result, err
	}
	defer response.Body.Close()
	var body struct {
		IDToken      string `json:"id_token"`
		RefreshToken string `json:"refresh_token"`
		Error        string `json:"error"`
	}
	if readAppleJSON(response.Body, &body) != nil {
		return result, appleUnavailable
	}
	if response.StatusCode != 200 {
		if body.Error == "invalid_grant" {
			return result, fault.Unauthorized
		}
		return result, appleUnavailable
	}
	verified, err := a.parse(ctx, body.IDToken, true)
	if err != nil {
		return result, err
	}
	if verified.Subject != claims.Subject || verified.Nonce != nonce || body.RefreshToken == "" || len(body.RefreshToken) > 8192 {
		return result, fault.Unauthorized
	}
	result = AppleCredential{Subject: verified.Subject, RefreshToken: body.RefreshToken, IssuedAt: verified.IssuedAt.Unix()}
	if verified.Email != "" && len(verified.Email) <= 254 && (string(verified.EmailVerified) == "true" || string(verified.EmailVerified) == `"true"`) {
		result.Email = &verified.Email
	}
	return result, nil
}

func (a *AppleClient) Notification(ctx context.Context, raw string) (AppleEvent, error) {
	claims, err := a.parse(ctx, raw, false)
	if err != nil {
		return AppleEvent{}, err
	}
	event := claims.Events
	if claims.ID == "" || event.Subject == "" || len(event.Subject) > 255 || event.EventTime <= 0 ||
		event.EventTime > time.Now().Unix() {
		return AppleEvent{}, fault.Unauthorized
	}
	switch event.Type {
	case "email-enabled", "email-disabled", "consent-revoked", "account-deleted":
		return event, nil
	default:
		return AppleEvent{}, appleInvalid
	}
}

func (a *AppleClient) Revoke(ctx context.Context, refreshToken string) error {
	response, err := a.post(ctx, "/auth/revoke", url.Values{"token": {refreshToken}, "token_type_hint": {"refresh_token"}})
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return appleUnavailable
	}
	return nil
}
