package product

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
)

type NotificationToken struct {
	Token       string `json:"token"`
	Environment string `json:"environment"`
	AppVersion  string `json:"app_version"`
}

func (s *Service) SaveNotificationToken(ctx context.Context, p Session, in NotificationToken) (Object, error) {
	decoded, err := hex.DecodeString(in.Token)
	if err != nil || len(decoded) > 128 || (len(decoded) < 16 && in.Token != "") || (in.Environment != "sandbox" && in.Environment != "production") || len(in.AppVersion) > 80 || in.AppVersion == "" {
		return nil, fault.Invalid
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) (Object, error) {
		if err := s.checkDevice(ctx, tx, p); err != nil {
			return nil, err
		}
		if in.Token == "" {
			_, err := tx.Exec(ctx, `DELETE FROM notification_tokens WHERE device_id=$1 AND user_id=$2`, p.DeviceID, p.UserID)
			return Object{"id": p.DeviceID, "version": 0}, err
		}
		token, err := s.seal(p.UserID, p.DeviceID, "notification-token", []byte(strings.ToLower(in.Token)))
		if err != nil {
			return nil, err
		}
		var version int64
		hash := sha256.Sum256(decoded)
		err = tx.QueryRow(ctx, `INSERT INTO notification_tokens(device_id,user_id,token_cipher,environment,app_version,version,token_digest)
    VALUES($1,$2,$3,$4,$5,nextval('notification_token_version'),$6) ON CONFLICT(device_id) DO UPDATE SET token_cipher=EXCLUDED.token_cipher,environment=EXCLUDED.environment,
    app_version=EXCLUDED.app_version,token_digest=EXCLUDED.token_digest,
    version=CASE WHEN notification_tokens.token_digest=EXCLUDED.token_digest AND notification_tokens.environment=EXCLUDED.environment
                 THEN notification_tokens.version ELSE EXCLUDED.version END,updated_at=now() RETURNING version`,
			p.DeviceID, p.UserID, token, in.Environment, in.AppVersion, hash[:]).Scan(&version)
		return Object{"id": p.DeviceID, "version": version}, err
	})
}

type MessageReceipt struct {
	Message  string `json:"message_id"`
	Version  int64  `json:"message_version"`
	Stage    string `json:"stage"`
	Observed int64  `json:"observed_at_ms"`
}

func (s *Service) MessageReceipts(ctx context.Context, p Session, items []MessageReceipt) ([]Object, error) {
	if len(items) == 0 || len(items) > 32 {
		return nil, fault.Invalid
	}
	recorded := make([]MessageReceipt, 0, len(items))
	recordedRuns := map[string]string{}
	results, err := withTx(ctx, s.pool, func(tx pgx.Tx) ([]Object, error) {
		if err := s.checkDevice(ctx, tx, p); err != nil {
			return nil, err
		}
		results := make([]Object, 0, len(items))
		for _, r := range items {
			if !isID(r.Message) || r.Version <= 0 || (r.Stage != "stored" && r.Stage != "displayed") || r.Observed <= 0 || r.Observed > time.Now().Add(time.Hour).UnixMilli() {
				return nil, fault.Invalid
			}
			var sourceRun *string
			err := tx.QueryRow(ctx, `SELECT source_run_id::text FROM messages WHERE id=$1 AND user_id=$2 AND version=$3 AND body IS NOT NULL`, r.Message, p.UserID, r.Version).Scan(&sourceRun)
			exists := err == nil
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, err
			}
			status := "rejected"
			if exists {
				tag, err := tx.Exec(ctx, `INSERT INTO message_receipts(user_id,device_id,message_id,message_version,stage,observed_at) VALUES($1,$2,$3,$4,$5,$6)
    ON CONFLICT DO NOTHING`, p.UserID, p.DeviceID, r.Message, r.Version, r.Stage, time.UnixMilli(r.Observed))
				if err != nil {
					return nil, err
				}
				status = "accepted"
				if tag.RowsAffected() == 1 {
					recorded = append(recorded, r)
					if sourceRun != nil {
						recordedRuns[r.Message] = *sourceRun
					}
				}
				if tag.RowsAffected() == 0 {
					status = "duplicate"
				}
			}
			results = append(results, Object{"id": r.Message, "status": status, "retryable": false})
		}
		entries := []timelineEntry{}
		for _, receipt := range recorded {
			var task, occurrence, run string
			err := tx.QueryRow(ctx, `SELECT oc.task_id::text,oc.id::text,cr.run_id::text FROM messages m JOIN conversation_runs cr ON cr.run_id=m.source_run_id JOIN task_occurrences oc ON oc.id=cr.occurrence_id WHERE m.id=$1 AND m.user_id=$2 AND cr.user_id=$2 AND oc.user_id=$2`, receipt.Message, p.UserID).Scan(&task, &occurrence, &run)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			if err != nil {
				return nil, err
			}
			message := strings.ToLower(receipt.Message)
			entries = append(entries, timelineEntry{Task: task, Event: taskEvent{Key: "receipt:" + message + ":" + strconv.FormatInt(receipt.Version, 10) + ":" + receipt.Stage, Kind: "client_" + receipt.Stage, Occurrence: occurrence, Run: run, Message: message}})
		}
		if err := appendTaskEvents(ctx, tx, p.UserID, entries); err != nil {
			return nil, err
		}
		return results, nil
	})
	if err == nil {
		for _, receipt := range recorded {
			jobs.Observe(jobs.WithObservation(ctx, jobs.Lease{RunID: recordedRuns[receipt.Message]}), "receipt_recorded", "message_id", receipt.Message, "message_version", receipt.Version, "stage", receipt.Stage)
		}
	}
	return results, err
}

type pushClient struct {
	mu                 sync.Mutex
	jwtToken           string
	validUntil         time.Time
	key                *ecdsa.PrivateKey
	keyID, team, topic string
	client             *http.Client
}

func configuredPush() *pushClient {
	path := os.Getenv("APNS_KEY_PATH")
	keyID, team, topic := os.Getenv("APNS_KEY_ID"), os.Getenv("APNS_TEAM_ID"), os.Getenv("APNS_TOPIC")
	if path == "" || keyID == "" || team == "" || topic == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(*ecdsa.PrivateKey)
	if err != nil || !ok || key.Curve != elliptic.P256() {
		return nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &pushClient{key: key, keyID: keyID, team: team, topic: topic, client: &http.Client{
		Timeout: 5 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (p *pushClient) jwt() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.jwtToken != "" && p.validUntil.After(time.Now()) {
		return p.jwtToken, nil
	}
	header, _ := json.Marshal(Object{"alg": "ES256", "kid": p.keyID})
	claims, _ := json.Marshal(Object{"iss": p.team, "iat": time.Now().Unix()})
	enc := base64.RawURLEncoding
	payload := enc.EncodeToString(header) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(payload))
	r, s, err := ecdsa.Sign(rand.Reader, p.key, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	p.jwtToken = payload + "." + enc.EncodeToString(sig)
	p.validUntil = time.Now().Add(40 * time.Minute)
	return p.jwtToken, nil
}

func queueNotifications(ctx context.Context, tx pgx.Tx, owner, message string) error {
	deadline := time.Now().Add(20 * time.Minute)
	rows, err := tx.Query(ctx, `INSERT INTO notifications(id,user_id,message_id,device_id,token_version,deadline)
  SELECT gen_random_uuid(),t.user_id,$2,t.device_id,t.version,$3 FROM notification_tokens t JOIN devices d ON d.id=t.device_id
  WHERE t.user_id=$1 AND d.active ON CONFLICT DO NOTHING RETURNING id::text`, owner, message, deadline)
	if err != nil {
		return err
	}
	pending, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, notification := range pending {
		if err = job(ctx, tx, owner, "notify", "notify:"+notification, Object{"notification_id": notification}, deadline); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) Notify(ctx context.Context, l jobs.Lease) ([]byte, error) {
	var in struct {
		ID string `json:"notification_id"`
	}
	if json.Unmarshal(l.Payload, &in) != nil || !isID(in.ID) {
		return nil, fault.Invalid
	}
	var device, env, conversation, message string
	var cipher []byte
	var version int64
	err := s.pool.QueryRow(ctx, `SELECT n.device_id::text,coalesce(t.environment,''),m.conversation_id::text,m.id::text,
  CASE WHEN d.active AND u.active AND m.body IS NOT NULL AND t.version=n.token_version THEN t.token_cipher END,n.token_version
  FROM notifications n JOIN devices d ON d.id=n.device_id JOIN users u ON u.id=n.user_id
  JOIN messages m ON m.id=n.message_id LEFT JOIN notification_tokens t ON t.device_id=n.device_id
  WHERE n.id=$1 AND n.user_id=$2 AND n.state='pending'`, in.ID, l.UserID).Scan(&device, &env, &conversation, &message, &cipher, &version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	state := "suppressed"
	invalid := false
	if cipher != nil && s.push != nil {
		token, e := s.open(l.UserID, device, "notification-token", cipher)
		if e != nil {
			return nil, e
		}
		state, invalid, err = s.push.send(ctx, env, string(token), in.ID, conversation, message, l.Deadline)
		if err != nil {
			return nil, err
		}
	}
	updated, err := withTx(ctx, s.pool, func(tx pgx.Tx) (bool, error) {
		if _, e := auth.Lock(ctx, tx, l.UserID, false); e != nil {
			return false, e
		}
		tag, e := tx.Exec(ctx, `UPDATE notifications n SET state=$2 WHERE n.id=$1 AND n.state='pending' AND EXISTS
    (SELECT 1 FROM jobs WHERE id=$3 AND lease_token=$4 AND state='leased' AND lease_until>now())`, in.ID, state, l.JobID, l.Token)
		if e != nil {
			return false, e
		}
		if invalid && tag.RowsAffected() == 1 {
			_, e = tx.Exec(ctx, `DELETE FROM notification_tokens WHERE device_id=$1 AND version=$2`, device, version)
		}
		if e == nil && tag.RowsAffected() == 1 {
			var run *string
			if e = tx.QueryRow(ctx, `SELECT source_run_id::text FROM messages WHERE id=$1 AND user_id=$2`, message, l.UserID).Scan(&run); e != nil {
				return false, e
			}
			if run != nil {
				e = appendRunTaskEvent(ctx, tx, l.UserID, *run, taskEvent{Key: "notification:" + in.ID, Kind: "notification_" + state, Reason: state, Message: message})
			}
		}
		return tag.RowsAffected() == 1, e
	})
	if err == nil && updated {
		jobs.Observe(jobs.WithObservation(ctx, l), "notification_finished", "notification_id", in.ID, "message_id", message, "result", state)
	}
	return nil, err
}

func (p *pushClient) send(ctx context.Context, env, token, notification, conversation, message string, deadline time.Time) (string, bool, error) {
	host := "https://api.push.apple.com"
	if env == "sandbox" {
		host = "https://api.sandbox.push.apple.com"
	}
	body, _ := json.Marshal(Object{"aps": Object{"alert": "小皮有一条新结果"}, "conversation_id": conversation, "message_id": message})
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/3/device/"+token, strings.NewReader(string(body)))
	if err != nil {
		return "", false, err
	}
	auth, err := p.jwt()
	if err != nil {
		return "", false, err
	}
	request.Header.Set("authorization", "bearer "+auth)
	request.Header.Set("apns-topic", p.topic)
	request.Header.Set("apns-push-type", "alert")
	request.Header.Set("apns-id", notification)
	request.Header.Set("apns-collapse-id", message)
	request.Header.Set("apns-expiration", strconv.FormatInt(deadline.Unix(), 10))
	response, err := p.client.Do(request)
	if err != nil {
		return "", false, errors.New("notification transport unavailable")
	}
	defer response.Body.Close()
	switch {
	case response.StatusCode == 200:
		return "accepted", false, nil
	case response.StatusCode == 410:
		return "failed", true, nil
	case response.StatusCode == 429 || response.StatusCode >= 500:
		return "", false, errors.New("notification retryable")
	default:
		return "failed", false, nil
	}
}
