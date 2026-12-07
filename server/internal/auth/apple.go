package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"personal-agent/server/internal/fault"
)

var appleUnavailable = fault.New(503, "identity_provider_unavailable")
var appleInvalid = fault.New(400, "invalid_apple_request")

type AppleLogin struct {
	ChallengeToken    string `json:"challenge_token"`
	IdentityToken     string `json:"identity_token"`
	AuthorizationCode string `json:"authorization_code"`
}

type AppleChallenge struct {
	ChallengeToken string `json:"challenge_token"`
	Nonce          string `json:"nonce"`
	ExpiresAtMs    int64  `json:"expires_at_ms"`
}

type appleChallengeState struct {
	Purpose   string `json:"purpose"`
	UserID    string `json:"user_id"`
	Nonce     string `json:"nonce"`
	ExpiresAt int64  `json:"expires_at"`
}

type AppleService struct {
	identity *Service
	provider AppleProvider
	aead     cipher.AEAD
}

func NewAppleService(identity *Service, key []byte, provider AppleProvider) (*AppleService, error) {
	if identity == nil || len(key) != 32 || provider == nil {
		return nil, errors.New("Apple identity requires authentication, data key and provider")
	}
	derived := hmac.New(sha256.New, key)
	derived.Write([]byte("xiaopi/apple-identity/v1"))
	block, err := aes.NewCipher(derived.Sum(nil))
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &AppleService{identity: identity, provider: provider, aead: aead}, nil
}

func (a *AppleService) seal(userID, purpose string, value []byte) ([]byte, error) {
	nonce := make([]byte, a.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	aad := []byte("xiaopi/apple/v1\n" + userID + "\n" + purpose)
	return a.aead.Seal(nonce, nonce, value, aad), nil
}

func (a *AppleService) open(userID, purpose string, value []byte) ([]byte, error) {
	if len(value) < a.aead.NonceSize()+a.aead.Overhead() {
		return nil, appleInvalid
	}
	aad := []byte("xiaopi/apple/v1\n" + userID + "\n" + purpose)
	return a.aead.Open(nil, value[:a.aead.NonceSize()], value[a.aead.NonceSize():], aad)
}

func (a *AppleService) Challenge(purpose string, user Principal) (AppleChallenge, error) {
	var result AppleChallenge
	if purpose != "login" && purpose != "link" {
		return result, appleInvalid
	}
	if purpose == "link" && (user.UserID == "" || user.DeviceID != "") {
		return result, fault.Unauthorized
	}
	nonce, err := token("")
	if err != nil {
		return result, err
	}
	state := appleChallengeState{Purpose: purpose, Nonce: nonce, ExpiresAt: time.Now().Add(5 * time.Minute).Unix()}
	if purpose == "link" {
		state.UserID = user.UserID
	}
	body, err := json.Marshal(state)
	if err != nil {
		return result, err
	}
	encrypted, err := a.seal("challenge", "authorization", body)
	if err != nil {
		return result, err
	}
	return AppleChallenge{ChallengeToken: base64.RawURLEncoding.EncodeToString(encrypted), Nonce: nonce,
		ExpiresAtMs: state.ExpiresAt * 1000}, nil
}

func (a *AppleService) openChallenge(raw, purpose, userID string) (appleChallengeState, error) {
	var state appleChallengeState
	if raw == "" || len(raw) > 4096 {
		return state, fault.Unauthorized
	}
	encrypted, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return state, fault.Unauthorized
	}
	body, err := a.open("challenge", "authorization", encrypted)
	if err != nil || json.Unmarshal(body, &state) != nil || state.Purpose != purpose || state.UserID != userID ||
		state.ExpiresAt <= time.Now().Unix() || state.Nonce == "" {
		return state, fault.Unauthorized
	}
	return state, nil
}

func (a *AppleService) Login(ctx context.Context, input AppleLogin) (map[string]any, error) {
	return a.authorize(ctx, input, nil)
}

func (a *AppleService) Link(ctx context.Context, user Principal, input AppleLogin) error {
	_, err := a.authorize(ctx, input, &user)
	return err
}

func (a *AppleService) authorize(ctx context.Context, input AppleLogin, binding *Principal) (map[string]any, error) {
	purpose, target := "login", ""
	if binding != nil {
		purpose, target = "link", binding.UserID
	}
	challenge, err := a.openChallenge(input.ChallengeToken, purpose, target)
	if err != nil {
		return nil, err
	}
	exchangeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	credential, err := a.provider.Exchange(exchangeCtx, input.IdentityToken, input.AuthorizationCode, challenge.Nonce)
	cancel()
	if err != nil {
		return nil, err
	}
	if credential.Subject == "" || len(credential.Subject) > 255 || credential.RefreshToken == "" || len(credential.RefreshToken) > 8192 {
		return nil, fault.Unauthorized
	}
	tx, err := a.identity.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// Login and binding take the same subject lock before the user-control lock.
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", credential.Subject); err != nil {
		return nil, err
	}
	var userID, state string
	var eventTime int64
	err = tx.QueryRow(ctx, "SELECT user_id::text FROM apple_identities WHERE subject=$1", credential.Subject).Scan(&userID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if binding != nil {
		if _, err = a.identity.CheckUserTx(ctx, tx, *binding); err != nil {
			return nil, err
		}
		if userID != "" && userID != target {
			return nil, fault.Conflict
		}
		var other string
		err = tx.QueryRow(ctx, "SELECT subject,state,last_event_at_seconds FROM apple_identities WHERE user_id=$1", target).Scan(&other, &state, &eventTime)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if other != "" && other != credential.Subject {
			return nil, fault.Conflict
		}
		userID = target
	} else if userID == "" {
		userID = uuid.NewString()
		if _, err = tx.Exec(ctx, "INSERT INTO users(id,email) VALUES($1,$2)", userID, credential.Email); err != nil {
			return nil, err
		}
		if _, err = tx.Exec(ctx, "INSERT INTO user_control(user_id) VALUES($1)", userID); err != nil {
			return nil, err
		}
	} else {
		if _, err = Lock(ctx, tx, userID, false); err != nil {
			return nil, err
		}
		var active bool
		if err = tx.QueryRow(ctx, `SELECT u.active,a.state,a.last_event_at_seconds FROM users u
            JOIN apple_identities a ON a.user_id=u.id WHERE u.id=$1`, userID).Scan(&active, &state, &eventTime); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, fault.Conflict
			}
			return nil, err
		}
		if state == "deleting" {
			return nil, fault.Conflict
		}
		if !active && state != "revoked" {
			return nil, fault.Unauthorized
		}
	}
	if credential.IssuedAt <= eventTime {
		return nil, fault.Unauthorized
	}
	encrypted, err := a.seal(userID, "refresh-token", []byte(credential.RefreshToken))
	if err != nil {
		return nil, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO apple_identities(user_id,subject,refresh_token_ciphertext,state,authorized_at_seconds)
		VALUES($1,$2,$3,'active',$4) ON CONFLICT(user_id) DO UPDATE SET
		refresh_token_ciphertext=excluded.refresh_token_ciphertext,state='active',
		authorized_at_seconds=GREATEST(apple_identities.authorized_at_seconds,excluded.authorized_at_seconds)
		WHERE apple_identities.subject=excluded.subject`, userID, credential.Subject, encrypted, credential.IssuedAt)
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "23505" {
			return nil, fault.Conflict
		}
		return nil, err
	}
	if _, err = tx.Exec(ctx, "UPDATE users SET active=true,email=COALESCE($2,email) WHERE id=$1", userID, credential.Email); err != nil {
		return nil, err
	}
	var session map[string]any
	if binding == nil {
		session, err = issueSession(ctx, tx, userID)
		if err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return session, nil
}

func issueSession(ctx context.Context, tx pgx.Tx, userID string) (map[string]any, error) {
	raw, err := token("usr_")
	if err != nil {
		return nil, err
	}
	expires := time.Now().Add(7 * 24 * time.Hour)
	if _, err = tx.Exec(ctx, "INSERT INTO sessions(token_hash,user_id,expires_at) VALUES($1,$2,$3)", Digest(raw), userID, expires); err != nil {
		return nil, err
	}
	return map[string]any{"access_token": raw, "user_id": userID, "expires_at_ms": expires.UnixMilli()}, nil
}

func (a *AppleService) Account(ctx context.Context, user Principal) (map[string]any, error) {
	tx, err := a.identity.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if _, err = a.identity.CheckUserTx(ctx, tx, user); err != nil {
		return nil, err
	}
	var subject, email *string
	err = tx.QueryRow(ctx, `SELECT a.subject,u.email FROM users u LEFT JOIN apple_identities a ON a.user_id=u.id
		WHERE u.id=$1`, user.UserID).Scan(&subject, &email)
	if err != nil {
		return nil, err
	}
	return map[string]any{"user_id": user.UserID, "apple_user_id": subject, "email": email}, tx.Commit(ctx)
}

// HandleNotification returns the affected user so the application can cancel in-flight workers.
func (a *AppleService) HandleNotification(ctx context.Context, payload string) (string, error) {
	verifyCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	event, err := a.provider.Notification(verifyCtx, payload)
	cancel()
	if err != nil {
		return "", err
	}
	if event.Type == "email-enabled" || event.Type == "email-disabled" {
		return "", nil
	}
	tx, err := a.identity.Pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", event.Subject); err != nil {
		return "", err
	}
	var userID, state string
	var authorized, previous int64
	err = tx.QueryRow(ctx, "SELECT user_id::text FROM apple_identities WHERE subject=$1", event.Subject).Scan(&userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if _, err = Lock(ctx, tx, userID, false); err != nil {
		return "", err
	}
	if err = tx.QueryRow(ctx, `SELECT state,authorized_at_seconds,last_event_at_seconds
        FROM apple_identities WHERE user_id=$1`, userID).Scan(&state, &authorized, &previous); err != nil {
		return "", err
	}
	if state == "deleting" || event.EventTime < previous || event.EventTime == previous && event.Type != "account-deleted" || event.EventTime < authorized {
		return "", nil
	}
	deleting := event.Type == "account-deleted"
	if err = a.identity.deactivateTx(ctx, tx, userID, deleting); err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, `UPDATE apple_identities SET last_event_at_seconds=$2,
		state=CASE WHEN $3 THEN 'deleting' ELSE 'revoked' END,refresh_token_ciphertext=NULL WHERE user_id=$1`,
		userID, event.EventTime, deleting); err != nil {
		return "", err
	}
	return userID, tx.Commit(ctx)
}

func (a *AppleService) RevokeForErasure(ctx context.Context, userID string) error {
	var encrypted []byte
	err := a.identity.Pool.QueryRow(ctx, "SELECT refresh_token_ciphertext FROM apple_identities WHERE user_id=$1 AND state='deleting'", userID).Scan(&encrypted)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && len(encrypted) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	refresh, err := a.open(userID, "refresh-token", encrypted)
	if err != nil {
		return err
	}
	return a.provider.Revoke(ctx, string(refresh))
}
