package product

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/agent"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/jobs"
)

type draftWriter struct {
	service      *Service
	lease        jobs.Lease
	conversation string
	version      int64
	text         string
}

func (d *draftWriter) fence(ctx context.Context, tx pgx.Tx) (int64, error) {
	if _, err := auth.Lock(ctx, tx, d.lease.UserID, true); err != nil {
		return 0, err
	}
	var version int64
	err := tx.QueryRow(ctx, `SELECT r.version FROM runs r JOIN jobs j ON j.id=r.active_job JOIN user_control u ON u.user_id=r.user_id
  JOIN conversation_runs cr ON cr.run_id=r.id
  WHERE r.id=$1 AND r.user_id=$2 AND r.state='running' AND r.deadline>now() AND r.auth_epoch=u.auth_epoch AND cr.memory_epoch=u.memory_epoch
  AND j.id=$3 AND j.state='leased' AND j.lease_token=$4 AND j.lease_until>now()`,
		d.lease.RunID, d.lease.UserID, d.lease.JobID, d.lease.Token).Scan(&version)
	if err == pgx.ErrNoRows {
		return 0, agent.ErrStale
	}
	return version, err
}

func (d *draftWriter) reset(ctx context.Context) error {
	version, err := withTx(ctx, d.service.pool, func(tx pgx.Tx) (int64, error) {
		runVersion, err := d.fence(ctx, tx)
		if err != nil {
			return 0, err
		}
		var generation int64
		err = tx.QueryRow(ctx, `INSERT INTO run_drafts(run_id,user_id,version,fragment_seq) VALUES($1,$2,1,0)
    ON CONFLICT(run_id) DO UPDATE SET version=run_drafts.version+1,fragment_seq=0,body=NULL RETURNING version`,
			d.lease.RunID, d.lease.UserID).Scan(&generation)
		if err != nil {
			return 0, err
		}
		if _, err = tx.Exec(ctx, `DELETE FROM draft_fragments WHERE run_id=$1`, d.lease.RunID); err != nil {
			return 0, err
		}
		_, err = addEvent(ctx, tx, d.lease.UserID, d.conversation, "draft_reset", Object{"run_id": d.lease.RunID, "run_version": runVersion,
			"draft_version": generation, "fragment_seq": 0})
		return generation, err
	})
	if err == nil {
		d.version = version
		d.text = ""
	}
	return err
}

func (d *draftWriter) append(ctx context.Context, delta string) error {
	if delta == "" {
		return nil
	}
	if len(d.text)+len(delta) > 32768 {
		return agent.ErrUncertain
	}
	full := d.text + delta
	_, err := withTx(ctx, d.service.pool, func(tx pgx.Tx) (bool, error) {
		runVersion, err := d.fence(ctx, tx)
		if err != nil {
			return false, err
		}
		cipher, err := d.service.seal(d.lease.UserID, d.conversation, "draft:"+d.lease.RunID, []byte(full))
		if err != nil {
			return false, err
		}
		var seq int64
		err = tx.QueryRow(ctx, `UPDATE run_drafts SET fragment_seq=fragment_seq+1,body=$3 WHERE run_id=$1 AND version=$2 RETURNING fragment_seq`,
			d.lease.RunID, d.version, cipher).Scan(&seq)
		if err == pgx.ErrNoRows {
			return false, agent.ErrStale
		}
		if err != nil {
			return false, err
		}
		chunk, err := d.service.seal(d.lease.UserID, d.conversation, draftFragmentKey(d.lease.RunID, d.version, seq), []byte(delta))
		if err != nil {
			return false, err
		}
		if _, err = tx.Exec(ctx, `INSERT INTO draft_fragments(run_id,draft_version,fragment_seq,body) VALUES($1,$2,$3,$4)`,
			d.lease.RunID, d.version, seq, chunk); err != nil {
			return false, err
		}
		_, err = addEvent(ctx, tx, d.lease.UserID, d.conversation, "draft_delta", Object{"run_id": d.lease.RunID,
			"run_version": runVersion, "draft_version": d.version, "fragment_seq": seq})
		return err == nil, err
	})
	if err == nil {
		if d.text == "" {
			jobs.Observe(jobs.WithObservation(ctx, d.lease), "draft_first_committed", "draft_version", d.version, "fragment_seq", 1)
		}
		d.text = full
	}
	return err
}

func draftFragmentKey(run string, version, seq int64) string {
	return fmt.Sprintf("draft-fragment:%s:%d:%d", run, version, seq)
}

func eventInteger(value any) int64 {
	switch number := value.(type) {
	case int64:
		return number
	case float64:
		return int64(number)
	case string:
		n, _ := strconv.ParseInt(number, 10, 64)
		return n
	default:
		return 0
	}
}

func (s *Service) fillDraftEvents(ctx context.Context, tx pgx.Tx, owner, conversation string, events []Event) error {
	for i := range events {
		event := &events[i]
		if event.Kind != "draft_delta" {
			continue
		}
		run, _ := event.Payload["run_id"].(string)
		version, seq := eventInteger(event.Payload["draft_version"]), eventInteger(event.Payload["fragment_seq"])
		if !isID(run) || version <= 0 || seq <= 0 {
			return agent.ErrUncertain
		}
		var fragment []byte
		err := tx.QueryRow(ctx, `SELECT f.body FROM draft_fragments f JOIN run_drafts d ON d.run_id=f.run_id AND d.version=f.draft_version
    JOIN runs r ON r.id=f.run_id JOIN conversation_runs cr ON cr.run_id=r.id JOIN user_control u ON u.user_id=r.user_id
    WHERE f.run_id=$1 AND f.draft_version=$2 AND f.fragment_seq=$3 AND d.user_id=$4 AND cr.conversation_id=$5
    AND u.memory_epoch=cr.memory_epoch AND r.state='running' AND r.deadline>now()`, run, version, seq, owner, conversation).Scan(&fragment)
		if err == pgx.ErrNoRows {
			event.Kind = "redacted"
			event.Payload = Object{}
			continue
		}
		if err != nil {
			return err
		}
		text, err := s.open(owner, conversation, draftFragmentKey(run, version, seq), fragment)
		if err != nil {
			return err
		}
		event.Payload["text"] = string(text)
	}
	return nil
}
