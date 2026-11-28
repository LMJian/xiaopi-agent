package checkpoint

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"io"
	"strings"
)

const EinoVersion = "v0.9.23"
const ProfileVersion = "m0-readonly-v1"
const MaxBytes = 1 << 20

// Store is scoped by the trusted application. SDK checkpoint IDs cannot choose a user/run.
type Store struct {
	pool          *pgxpool.Pool
	userID, runID string
	profile       string
	aead          cipher.AEAD
}

func New(pool *pgxpool.Pool, key []byte, userID, runID string) (*Store, error) {
	return NewWithProfile(pool, key, userID, runID, ProfileVersion)
}
func NewWithProfile(pool *pgxpool.Pool, key []byte, userID, runID, profile string) (*Store, error) {
	if profile == "" || len(profile) > 64 || strings.ContainsAny(profile, "\x00\n") {
		return nil, errors.New("invalid checkpoint profile")
	}

	if userID == "" || runID == "" || strings.ContainsAny(userID+runID, "\x00\n") {
		return nil, errors.New("invalid checkpoint scope")
	}
	if len(key) != 32 {
		return nil, errors.New("checkpoint key must contain 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Store{pool: pool, userID: userID, runID: runID, profile: profile, aead: aead}, nil
}
func (s *Store) aad(id string) []byte {
	return []byte(s.userID + "\x00" + s.runID + "\x00" + id + "\x00" + EinoVersion + "\x00" + s.profile + "\x001")
}
func (s *Store) Set(ctx context.Context, id string, value []byte) error {
	if len(value) > MaxBytes {
		return errors.New("checkpoint exceeds 1 MiB")
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	payload := s.aead.Seal(nonce, nonce, value, s.aad(id))
	_, err := s.pool.Exec(ctx, `INSERT INTO checkpoints(user_id,run_id,checkpoint_id,checkpoint_schema_version,agent_profile_version,eino_version,encrypted_payload) VALUES($1,$2,$3,1,$4,$5,$6) ON CONFLICT(user_id,run_id,checkpoint_id) DO UPDATE SET encrypted_payload=EXCLUDED.encrypted_payload,agent_profile_version=EXCLUDED.agent_profile_version,eino_version=EXCLUDED.eino_version,checkpoint_schema_version=1,updated_at=now()`, s.userID, s.runID, id, s.profile, EinoVersion, payload)
	return err
}
func (s *Store) Get(ctx context.Context, id string) ([]byte, bool, error) {
	var payload []byte
	var eino, profile string
	var version int
	err := s.pool.QueryRow(ctx, `SELECT encrypted_payload,eino_version,agent_profile_version,checkpoint_schema_version FROM checkpoints WHERE user_id=$1 AND run_id=$2 AND checkpoint_id=$3`, s.userID, s.runID, id).Scan(&payload, &eino, &profile, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if eino != EinoVersion || profile != s.profile || version != 1 {
		return nil, false, errors.New("checkpoint version incompatible")
	}
	if len(payload) < s.aead.NonceSize()+s.aead.Overhead() {
		return nil, false, errors.New("checkpoint corrupt")
	}
	value, err := s.aead.Open(nil, payload[:s.aead.NonceSize()], payload[s.aead.NonceSize():], s.aad(id))
	if err != nil {
		return nil, false, fmt.Errorf("checkpoint authentication failed")
	}
	return value, true, nil
}

func (s *Store) Encode(id string, value []byte) ([]byte, error) {
	if len(value) > MaxBytes {
		return nil, errors.New("checkpoint exceeds 1 MiB")
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, e := io.ReadFull(rand.Reader, nonce); e != nil {
		return nil, e
	}
	return s.aead.Seal(nonce, nonce, value, s.aad(id)), nil
}
func (s *Store) Decode(id string, payload []byte) ([]byte, error) {
	if len(payload) < s.aead.NonceSize()+s.aead.Overhead() {
		return nil, errors.New("encrypted value corrupt")
	}
	return s.aead.Open(nil, payload[:s.aead.NonceSize()], payload[s.aead.NonceSize():], s.aad(id))
}
func (s *Store) SetTx(ctx context.Context, tx pgx.Tx, id string, value []byte) error {
	payload, e := s.Encode(id, value)
	if e != nil {
		return e
	}
	_, e = tx.Exec(ctx, `INSERT INTO checkpoints(user_id,run_id,checkpoint_id,checkpoint_schema_version,agent_profile_version,eino_version,encrypted_payload) VALUES($1,$2,$3,1,$4,$5,$6) ON CONFLICT(user_id,run_id,checkpoint_id) DO UPDATE SET encrypted_payload=EXCLUDED.encrypted_payload,updated_at=now()`, s.userID, s.runID, id, s.profile, EinoVersion, payload)
	return e
}
