package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/argon2"
	"net/mail"
	"personal-agent/server/internal/fault"
	"strings"
	"time"
)

type Principal struct {
	UserID, DeviceID string
	TokenHash        []byte
}
type Service struct {
	BeforeInvalidRuns func(context.Context, pgx.Tx, string) error
	Pool              *pgxpool.Pool
	hashing           chan struct{}
}

func New(p *pgxpool.Pool) *Service { return &Service{Pool: p, hashing: make(chan struct{}, 2)} }
func Digest(token string) []byte   { v := sha256.Sum256([]byte(token)); return v[:] }
func token(prefix string) (string, error) {
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b), nil
}
func normalize(email string) (string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	a, e := mail.ParseAddress(email)
	if e != nil || a.Address != email || len(email) > 254 {
		return "", fault.Invalid
	}
	return email, nil
}
func validID(s string) bool { _, e := uuid.Parse(s); return e == nil }
func (s *Service) hash(ctx context.Context, password string, salt []byte) ([]byte, error) {
	select {
	case s.hashing <- struct{}{}:
		defer func() { <-s.hashing }()
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
		return nil, fault.Limited
	}
	return argon2.IDKey([]byte(password), salt, 3, 64*1024, 1, 32), nil
}
func (s *Service) CreateUser(ctx context.Context, email, password string) (string, error) {
	email, e := normalize(email)
	if e != nil || len(password) < 12 || len(password) > 128 {
		return "", fault.Invalid
	}
	salt := make([]byte, 16)
	if _, e = rand.Read(salt); e != nil {
		return "", e
	}
	hash, e := s.hash(ctx, password, salt)
	if e != nil {
		return "", e
	}
	id := uuid.NewString()
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return "", e
	}
	defer tx.Rollback(ctx)
	if _, e = tx.Exec(ctx, "INSERT INTO users(id,email,password_salt,password_hash) VALUES($1,$2,$3,$4)", id, email, salt, hash); e != nil {
		return "", e
	}
	if _, e = tx.Exec(ctx, "INSERT INTO user_control(user_id) VALUES($1)", id); e != nil {
		return "", e
	}
	return id, tx.Commit(ctx)
}

// Lock is the common user_control-first transaction order; not an authorization result from a model.
func Lock(ctx context.Context, tx pgx.Tx, userID string, active bool) (int64, error) {
	var enabled bool
	var epoch int64
	e := tx.QueryRow(ctx, "SELECT u.active,c.auth_epoch FROM user_control c JOIN users u ON u.id=c.user_id WHERE c.user_id=$1 FOR UPDATE OF c", userID).Scan(&enabled, &epoch)
	if errors.Is(e, pgx.ErrNoRows) {
		return 0, fault.NotFound
	}
	if e != nil {
		return 0, e
	}
	if active && !enabled {
		return 0, fault.Unauthorized
	}
	return epoch, nil
}
func (s *Service) Authenticate(ctx context.Context, t string) (Principal, error) {
	p := Principal{TokenHash: Digest(t)}
	var e error
	if strings.HasPrefix(t, "usr_") {
		e = s.Pool.QueryRow(ctx, "SELECT s.user_id::text FROM sessions s JOIN users u ON u.id=s.user_id WHERE s.token_hash=$1 AND NOT s.revoked AND s.expires_at>now() AND u.active", p.TokenHash).Scan(&p.UserID)
	} else if strings.HasPrefix(t, "dev_") {
		e = s.Pool.QueryRow(ctx, "SELECT d.user_id::text,d.id::text FROM device_tokens t JOIN devices d ON d.id=t.device_id JOIN users u ON u.id=d.user_id WHERE t.token_hash=$1 AND NOT t.revoked AND t.expires_at>now() AND d.active AND u.active", p.TokenHash).Scan(&p.UserID, &p.DeviceID)
	} else {
		return Principal{}, fault.Unauthorized
	}
	if errors.Is(e, pgx.ErrNoRows) {
		return Principal{}, fault.Unauthorized
	}
	return p, e
}
func (s *Service) CheckUserTx(ctx context.Context, tx pgx.Tx, p Principal) (int64, error) {
	if p.DeviceID != "" || p.UserID == "" {
		return 0, fault.Unauthorized
	}
	epoch, e := Lock(ctx, tx, p.UserID, true)
	if e != nil {
		return 0, e
	}
	var valid bool
	e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE token_hash=$1 AND user_id=$2 AND NOT revoked AND expires_at>now())", p.TokenHash, p.UserID).Scan(&valid)
	if e != nil {
		return 0, e
	}
	if !valid {
		return 0, fault.Unauthorized
	}
	return epoch, nil
}
func (s *Service) Login(ctx context.Context, email, password string) (map[string]any, error) {
	email, e := normalize(email)
	if e != nil || len(password) > 128 {
		return nil, fault.Unauthorized
	}
	var id string
	var salt, stored []byte
	var version int64
	e = s.Pool.QueryRow(ctx, "SELECT id::text,password_salt,password_hash,version FROM users WHERE email=$1 AND active", email).Scan(&id, &salt, &stored, &version)
	if e != nil && !errors.Is(e, pgx.ErrNoRows) {
		return nil, e
	}
	missing := errors.Is(e, pgx.ErrNoRows)
	if missing {
		salt = make([]byte, 16)
		stored = make([]byte, 32)
	}
	hash, e := s.hash(ctx, password, salt)
	if e != nil {
		return nil, e
	}
	good := subtle.ConstantTimeCompare(hash, stored) == 1 && !missing
	if missing {
		return nil, fault.Unauthorized
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback(ctx)
	if _, e = Lock(ctx, tx, id, true); e != nil {
		return nil, e
	}
	var failures int
	var locked *time.Time
	var current int64
	e = tx.QueryRow(ctx, "SELECT failed_logins,locked_until,version FROM users WHERE id=$1", id).Scan(&failures, &locked, &current)
	if e != nil {
		return nil, e
	}
	if current != version {
		return nil, fault.Unauthorized
	}
	if locked != nil && locked.After(time.Now()) {
		return nil, fault.Unauthorized
	}
	if locked != nil {
		failures = 0
	}
	if !good {
		failures++
		var until *time.Time
		if failures >= 5 {
			v := time.Now().Add(5 * time.Minute)
			until = &v
		}
		if _, e = tx.Exec(ctx, "UPDATE users SET failed_logins=$2,locked_until=$3 WHERE id=$1", id, failures, until); e != nil {
			return nil, e
		}
		if e = tx.Commit(ctx); e != nil {
			return nil, e
		}
		return nil, fault.Unauthorized
	}
	raw, e := token("usr_")
	if e != nil {
		return nil, e
	}
	expires := time.Now().Add(7 * 24 * time.Hour)
	if _, e = tx.Exec(ctx, "UPDATE users SET failed_logins=0,locked_until=NULL WHERE id=$1", id); e != nil {
		return nil, e
	}
	if _, e = tx.Exec(ctx, "INSERT INTO sessions(token_hash,user_id,expires_at) VALUES($1,$2,$3)", Digest(raw), id, expires); e != nil {
		return nil, e
	}
	if e = tx.Commit(ctx); e != nil {
		return nil, e
	}
	return map[string]any{"access_token": raw, "user_id": id, "expires_at_ms": expires.UnixMilli()}, nil
}

type Challenge struct {
	ID, UserID, DeviceID, Installation, Key, Nonce string
	Expires                                        time.Time
}

func (c Challenge) SigningPayload() string {
	return fmt.Sprintf("personal-agent/device/v1\n%s\n%s\n%s\n%s\n%s\n%d", c.ID, c.UserID, c.Installation, c.Key, c.Nonce, c.Expires.Unix())
}
func (c Challenge) Response() map[string]any {
	return map[string]any{"challenge_id": c.ID, "signing_payload": c.SigningPayload(), "expires_at_ms": c.Expires.UnixMilli()}
}
func (s *Service) Challenge(ctx context.Context, p Principal, installation, pub, deviceID string) (Challenge, error) {
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return Challenge{}, e
	}
	defer tx.Rollback(ctx)
	c := Challenge{ID: uuid.NewString(), UserID: p.UserID, Installation: installation, Key: pub, DeviceID: deviceID, Expires: time.Unix(time.Now().Add(time.Minute).Unix(), 0)}
	if deviceID == "" {
		if _, e = s.CheckUserTx(ctx, tx, p); e != nil {
			return c, e
		}
		key, err := base64.StdEncoding.DecodeString(pub)
		if err != nil || len(key) != ed25519.PublicKeySize || !validID(installation) {
			return c, fault.Invalid
		}
	} else {
		if !validID(deviceID) {
			return c, fault.NotFound
		}
		var key []byte
		e = tx.QueryRow(ctx, "SELECT user_id::text,installation_id::text,public_key FROM devices WHERE id=$1 AND active", deviceID).Scan(&c.UserID, &c.Installation, &key)
		if errors.Is(e, pgx.ErrNoRows) {
			return c, fault.NotFound
		}
		if e != nil {
			return c, e
		}
		c.Key = base64.StdEncoding.EncodeToString(key)
		if _, e = Lock(ctx, tx, c.UserID, true); e != nil {
			return c, e
		}
		var active bool
		if e = tx.QueryRow(ctx, "SELECT active FROM devices WHERE id=$1", deviceID).Scan(&active); e != nil {
			return c, e
		}
		if !active {
			return c, fault.NotFound
		}
		var existing Challenge
		existing.UserID = c.UserID
		existing.DeviceID = deviceID
		existing.Installation = c.Installation
		existing.Key = c.Key
		e = tx.QueryRow(ctx, "SELECT id::text,nonce,expires_at FROM device_challenges WHERE device_id=$1 AND NOT consumed AND expires_at>now() ORDER BY created_at DESC LIMIT 1", deviceID).Scan(&existing.ID, &existing.Nonce, &existing.Expires)
		if e == nil {
			return existing, tx.Commit(ctx)
		}
		if !errors.Is(e, pgx.ErrNoRows) {
			return c, e
		}
	}
	var n int
	if e = tx.QueryRow(ctx, "SELECT count(*) FROM device_challenges WHERE user_id=$1 AND NOT consumed AND expires_at>now()", c.UserID).Scan(&n); e != nil {
		return c, e
	}
	if n >= 10 {
		return c, fault.Limited
	}
	nonce, e := token("")
	if e != nil {
		return c, e
	}
	c.Nonce = nonce
	key, _ := base64.StdEncoding.DecodeString(c.Key)
	var did any
	if deviceID != "" {
		did = deviceID
	}
	_, e = tx.Exec(ctx, "INSERT INTO device_challenges(id,user_id,device_id,installation_id,public_key,nonce,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7)", c.ID, c.UserID, did, c.Installation, key, c.Nonce, c.Expires)
	if e != nil {
		return c, e
	}
	return c, tx.Commit(ctx)
}
func (s *Service) Register(ctx context.Context, p Principal, challengeID, signature, refreshDevice string) (map[string]any, error) {
	if !validID(challengeID) {
		return nil, fault.Invalid
	}
	sig, e := base64.StdEncoding.DecodeString(signature)
	if e != nil || len(sig) != ed25519.SignatureSize {
		return nil, fault.Unauthorized
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback(ctx)
	var c Challenge
	var did *string
	var key []byte
	var used bool
	e = tx.QueryRow(ctx, "SELECT id::text,user_id::text,device_id::text,installation_id::text,public_key,nonce,expires_at,consumed FROM device_challenges WHERE id=$1", challengeID).Scan(&c.ID, &c.UserID, &did, &c.Installation, &key, &c.Nonce, &c.Expires, &used)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, fault.NotFound
	}
	if e != nil {
		return nil, e
	}
	c.Key = base64.StdEncoding.EncodeToString(key)
	if refreshDevice == "" {
		if p.UserID != c.UserID || did != nil {
			return nil, fault.NotFound
		}
		if _, e = s.CheckUserTx(ctx, tx, p); e != nil {
			return nil, e
		}
	} else {
		if did == nil || *did != refreshDevice {
			return nil, fault.NotFound
		}
		if _, e = Lock(ctx, tx, c.UserID, true); e != nil {
			return nil, e
		}
	}
	if used || !c.Expires.After(time.Now()) {
		return nil, fault.Conflict
	}
	if !ed25519.Verify(key, []byte(c.SigningPayload()), sig) {
		return nil, fault.Unauthorized
	}
	tag, e := tx.Exec(ctx, "UPDATE device_challenges SET consumed=true WHERE id=$1 AND NOT consumed AND expires_at>now()", c.ID)
	if e != nil {
		return nil, e
	}
	if tag.RowsAffected() != 1 {
		return nil, fault.Conflict
	}
	id := refreshDevice
	var version int64
	if id == "" {
		id = uuid.NewString()
		e = tx.QueryRow(ctx, `INSERT INTO devices(id,user_id,installation_id,public_key,created_session) VALUES($1,$2,$3,$4,$5) ON CONFLICT(user_id,installation_id) DO UPDATE SET public_key=EXCLUDED.public_key,active=true,registration_version=devices.registration_version+1,created_session=EXCLUDED.created_session RETURNING id::text,registration_version`, id, c.UserID, c.Installation, key, p.TokenHash).Scan(&id, &version)
	} else {
		e = tx.QueryRow(ctx, "SELECT registration_version FROM devices WHERE id=$1 AND user_id=$2 AND active AND public_key=$3", id, c.UserID, key).Scan(&version)
	}
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, fault.NotFound
	}
	if e != nil {
		return nil, e
	}
	raw, e := token("dev_")
	if e != nil {
		return nil, e
	}
	expires := time.Now().Add(15 * time.Minute)
	if _, e = tx.Exec(ctx, "UPDATE device_tokens SET revoked=true WHERE device_id=$1", id); e != nil {
		return nil, e
	}
	if _, e = tx.Exec(ctx, "INSERT INTO device_tokens(token_hash,device_id,expires_at) VALUES($1,$2,$3)", Digest(raw), id, expires); e != nil {
		return nil, e
	}
	if e = tx.Commit(ctx); e != nil {
		return nil, e
	}
	return map[string]any{"device_id": id, "registration_version": version, "device_token": raw, "expires_at_ms": expires.UnixMilli()}, nil
}
func (s *Service) Device(ctx context.Context, p Principal, id string) (map[string]any, error) {
	if !validID(id) || p.DeviceID != "" && p.DeviceID != id {
		return nil, fault.NotFound
	}
	var v int64
	var active bool
	e := s.Pool.QueryRow(ctx, "SELECT registration_version,active FROM devices WHERE id=$1 AND user_id=$2", id, p.UserID).Scan(&v, &active)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, fault.NotFound
	}
	if e != nil {
		return nil, e
	}
	return map[string]any{"device_id": id, "registration_version": v, "active": active}, nil
}
func (s *Service) RevokeDevice(ctx context.Context, p Principal, id string) error {
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e = s.CheckUserTx(ctx, tx, p); e != nil {
		return e
	}
	tag, e := tx.Exec(ctx, "UPDATE devices SET active=false,registration_version=registration_version+1 WHERE id=$1 AND user_id=$2", id, p.UserID)
	if e != nil {
		return e
	}
	if tag.RowsAffected() != 1 {
		return fault.NotFound
	}
	if _, e = tx.Exec(ctx, "UPDATE device_tokens SET revoked=true WHERE device_id=$1", id); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, "UPDATE runs SET state='canceled',reason='device_revoked',version=version+1 WHERE origin_device=$1 AND state NOT IN ('succeeded','failed','canceled')", id); e != nil {
		return e
	}
	if e = s.cancelInvalidRuns(ctx, tx, p.UserID); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func (s *Service) Logout(ctx context.Context, p Principal) error {
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e = s.CheckUserTx(ctx, tx, p); e != nil {
		return e
	}
	for _, q := range []string{"UPDATE sessions SET revoked=true WHERE token_hash=$1", "UPDATE device_tokens SET revoked=true WHERE device_id IN (SELECT id FROM devices WHERE created_session=$1)", "UPDATE devices SET active=false,registration_version=registration_version+1 WHERE created_session=$1 AND active"} {
		if _, e = tx.Exec(ctx, q, p.TokenHash); e != nil {
			return e
		}
	}
	if e = s.cancelInvalidRuns(ctx, tx, p.UserID); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func (s *Service) DeleteAccount(ctx context.Context, p Principal) error {
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e = s.CheckUserTx(ctx, tx, p); e != nil {
		return e
	}
	for _, q := range []string{"UPDATE users SET active=false,version=version+1 WHERE id=$1", "UPDATE user_control SET auth_epoch=auth_epoch+1 WHERE user_id=$1", "UPDATE sessions SET revoked=true WHERE user_id=$1", "UPDATE devices SET active=false,registration_version=registration_version+1 WHERE user_id=$1", "UPDATE runs SET state='canceled',reason='account_deleted',version=version+1 WHERE user_id=$1 AND state NOT IN ('succeeded','failed','canceled')", "UPDATE jobs SET state='canceled' WHERE user_id=$1 AND queue='agent' AND state IN ('queued','leased')"} {
		if _, e = tx.Exec(ctx, q, p.UserID); e != nil {
			return e
		}
	}
	if e = s.cancelInvalidRuns(ctx, tx, p.UserID); e != nil {
		return e
	}
	if _, e = tx.Exec(ctx, `INSERT INTO jobs(id,user_id,queue,kind,dedupe_key,state,deadline) VALUES($1,$2,'control','account_erase','account_erase','queued',now()+interval '1 day') ON CONFLICT(user_id,dedupe_key) DO NOTHING`, uuid.NewString(), p.UserID); e != nil {
		return e
	}
	return tx.Commit(ctx)
}
func (s *Service) Erase(ctx context.Context, userID string) error {
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback(ctx)
	if _, e = Lock(ctx, tx, userID, false); e != nil {
		return e
	}
	var active bool
	if e = tx.QueryRow(ctx, "SELECT active FROM users WHERE id=$1", userID).Scan(&active); e != nil {
		return e
	}
	if active {
		return fault.Conflict
	}
	for _, q := range []string{"DELETE FROM device_tokens WHERE device_id IN (SELECT id FROM devices WHERE user_id=$1)", "DELETE FROM device_challenges WHERE user_id=$1", "DELETE FROM sessions WHERE user_id=$1", "UPDATE users SET email='deleted:'||id::text,password_hash=''::bytea,password_salt=''::bytea WHERE id=$1", "UPDATE devices SET public_key=decode(repeat('00',32),'hex') WHERE user_id=$1", "UPDATE runs SET result=NULL WHERE user_id=$1", "UPDATE model_steps SET result=NULL WHERE user_id=$1", "DELETE FROM checkpoints WHERE user_id=$1::text"} {
		if _, e = tx.Exec(ctx, q, userID); e != nil {
			return e
		}
	}
	return tx.Commit(ctx)
}

// Caller already holds user_control; revoke the entire bound execution atomically.
func (s *Service) cancelInvalidRuns(ctx context.Context, tx pgx.Tx, user string) error {
	if s.BeforeInvalidRuns != nil {
		if err := s.BeforeInvalidRuns(ctx, tx, user); err != nil {
			return err
		}
	}

	for _, q := range []string{
		`UPDATE runs r SET state='canceled',reason='identity_revoked',version=version+1 WHERE r.user_id=$1 AND r.state NOT IN ('succeeded','failed','canceled') AND (NOT EXISTS(SELECT 1 FROM users u WHERE u.id=r.user_id AND u.active) OR (r.origin_device IS NOT NULL AND NOT EXISTS(SELECT 1 FROM devices d WHERE d.id=r.origin_device AND d.active AND d.registration_version=r.device_version)))`,
		`UPDATE jobs SET state='canceled',lease_token=NULL WHERE user_id=$1 AND run_id IN (SELECT id FROM runs WHERE user_id=$1 AND state='canceled') AND state IN ('queued','leased')`,
		`UPDATE run_waits SET state='canceled' WHERE user_id=$1 AND run_id IN (SELECT id FROM runs WHERE user_id=$1 AND state='canceled') AND state IN ('preparing','ready')`,
		`DELETE FROM run_slots WHERE user_id=$1 AND run_id IN (SELECT id FROM runs WHERE user_id=$1 AND state='canceled')`,
	} {
		if _, e := tx.Exec(ctx, q, user); e != nil {
			return e
		}
	}
	return nil
}
