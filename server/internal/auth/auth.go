package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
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
}

func New(p *pgxpool.Pool) *Service { return &Service{Pool: p} }
func Digest(token string) []byte   { v := sha256.Sum256([]byte(token)); return v[:] }
func token(prefix string) (string, error) {
	b := make([]byte, 32)
	if _, e := rand.Read(b); e != nil {
		return "", e
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b), nil
}
func validID(s string) bool { _, e := uuid.Parse(s); return e == nil }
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
	c := Challenge{ID: uuid.NewString(), UserID: p.UserID, DeviceID: deviceID, Expires: time.Unix(time.Now().Add(time.Minute).Unix(), 0)}
	var key []byte
	if deviceID == "" {
		if _, e = s.CheckUserTx(ctx, tx, p); e != nil {
			return c, e
		}
		id, err := uuid.Parse(installation)
		if err != nil {
			return c, fault.Invalid
		}
		// Register reconstructs the signed payload from the persisted UUID and key.
		c.Installation = id.String()
		key, err = base64.StdEncoding.DecodeString(pub)
		if err != nil || len(key) != ed25519.PublicKeySize {
			return c, fault.Invalid
		}
		c.Key = base64.StdEncoding.EncodeToString(key)
	} else {
		if !validID(deviceID) {
			return c, fault.NotFound
		}
		e = tx.QueryRow(ctx, "SELECT user_id::text FROM devices WHERE id=$1 AND active", deviceID).Scan(&c.UserID)
		if errors.Is(e, pgx.ErrNoRows) {
			return c, fault.NotFound
		}
		if e != nil {
			return c, e
		}
		if _, e = Lock(ctx, tx, c.UserID, true); e != nil {
			return c, e
		}
		e = tx.QueryRow(ctx, "SELECT installation_id::text,public_key FROM devices WHERE id=$1 AND active", deviceID).Scan(&c.Installation, &key)
		if errors.Is(e, pgx.ErrNoRows) {
			return c, fault.NotFound
		}
		if e != nil {
			return c, e
		}
		c.Key = base64.StdEncoding.EncodeToString(key)
		existing := c
		e = tx.QueryRow(ctx, "SELECT id::text,nonce,expires_at FROM device_challenges WHERE device_id=$1 AND public_key=$2 AND NOT consumed AND expires_at>now() ORDER BY created_at DESC LIMIT 1", deviceID, key).Scan(&existing.ID, &existing.Nonce, &existing.Expires)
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
	if e = s.deactivateTx(ctx, tx, p.UserID, true); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

func (s *Service) deactivateTx(ctx context.Context, tx pgx.Tx, userID string, deleting bool) error {
	for _, q := range []string{"UPDATE users SET active=false,version=version+1 WHERE id=$1", "UPDATE user_control SET auth_epoch=auth_epoch+1 WHERE user_id=$1", "UPDATE sessions SET revoked=true WHERE user_id=$1", "UPDATE devices SET active=false,registration_version=registration_version+1 WHERE user_id=$1", "UPDATE jobs SET state='canceled' WHERE user_id=$1 AND queue='agent' AND state IN ('queued','leased')"} {
		if _, e := tx.Exec(ctx, q, userID); e != nil {
			return e
		}
	}
	reason := "identity_revoked"
	if deleting {
		reason = "account_deleted"
	}
	if _, e := tx.Exec(ctx, "UPDATE runs SET state='canceled',reason=$2,version=version+1 WHERE user_id=$1 AND state NOT IN ('succeeded','failed','canceled')", userID, reason); e != nil {
		return e
	}
	if e := s.cancelInvalidRuns(ctx, tx, userID); e != nil {
		return e
	}
	if deleting {
		if _, e := tx.Exec(ctx, "UPDATE apple_identities SET state='deleting' WHERE user_id=$1", userID); e != nil {
			return e
		}
		_, e := tx.Exec(ctx, `INSERT INTO jobs(id,user_id,queue,kind,dedupe_key,state,deadline) VALUES($1,$2,'control','account_erase','account_erase','queued',now()+interval '1 day') ON CONFLICT(user_id,dedupe_key) DO NOTHING`, uuid.NewString(), userID)
		return e
	}
	return nil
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
	for _, q := range []string{"DELETE FROM apple_identities WHERE user_id=$1", "DELETE FROM device_tokens WHERE device_id IN (SELECT id FROM devices WHERE user_id=$1)", "DELETE FROM device_challenges WHERE user_id=$1", "DELETE FROM sessions WHERE user_id=$1", "UPDATE users SET email=NULL WHERE id=$1", "UPDATE devices SET public_key=decode(repeat('00',32),'hex') WHERE user_id=$1", "UPDATE runs SET result=NULL WHERE user_id=$1", "UPDATE model_steps SET result=NULL WHERE user_id=$1", "DELETE FROM checkpoints WHERE user_id=$1::text"} {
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
