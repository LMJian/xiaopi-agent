package product

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/auth"
	"personal-agent/server/internal/fault"
	"personal-agent/server/internal/jobs"
)

type Memory struct {
	ID      string   `json:"memory_id"`
	Version int64    `json:"version"`
	Content string   `json:"content"`
	Origin  string   `json:"origin"`
	Status  string   `json:"status"`
	Sources []string `json:"source_refs"`
}

const memoryColumns = `id::text,version,content,origin,status,source_message_id::text,source_conversation_id::text`

func (s *Service) memoryRow(row pgx.Row, owner string) (Memory, error) {
	var m Memory
	var blob []byte
	var message, conversation string
	err := row.Scan(&m.ID, &m.Version, &blob, &m.Origin, &m.Status, &message, &conversation)
	if err != nil {
		return m, notFound(err)
	}
	if blob == nil {
		return m, fault.NotFound
	}
	raw, err := s.open(owner, m.ID, "memory", blob)
	if err != nil {
		return m, err
	}
	m.Content = string(raw)
	m.Sources = []string{"v1/conversations/" + conversation + "/messages/" + message}
	return m, nil
}

func (s *Service) Memories(ctx context.Context, p Session, cursor string) (Object, error) {
	if cursor != "" && !isID(cursor) {
		return nil, fault.Invalid
	}
	rows, err := s.pool.Query(ctx, `SELECT `+memoryColumns+` FROM memories WHERE user_id=$1 AND status<>'revoked'
        AND (NULLIF($2,'') IS NULL OR id<NULLIF($2,'')::uuid) ORDER BY id DESC LIMIT $3`, p.UserID, cursor, pageSize+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Memory, 0, pageSize)
	for rows.Next() {
		m, e := s.memoryRow(rows, p.UserID)
		if e != nil {
			return nil, e
		}
		out = append(out, m)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > pageSize {
		return Object{"items": out[:pageSize], "next_cursor": out[pageSize-1].ID}, nil
	}
	return Object{"items": out}, nil
}

type UpdateMemory struct {
	Version int64  `json:"expected_version"`
	Content string `json:"content"`
	Key     string `json:"idempotency_key"`
}

func (s *Service) MutateMemory(ctx context.Context, p Session, mid string, in UpdateMemory, remove bool) (any, error) {
	body := strings.TrimSpace(in.Content)
	if !isID(mid) || !isID(in.Key) || in.Version < 1 || (!remove && (body == "" || utf8.RuneCountInString(body) > 8192)) {
		return nil, fault.Invalid
	}
	mid = strings.ToLower(mid)
	return withTx(ctx, s.pool, func(tx pgx.Tx) (any, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return nil, err
		}
		scope := "memory:" + mid
		input := Object{"content": in.Content, "version": in.Version, "delete": remove}
		if value, exists, err := commandReplay(ctx, tx, p.UserID, scope, in.Key, input); err != nil || exists {
			if err != nil {
				return nil, err
			}
			if remove {
				return value, nil
			}
			// Rehydrate current authorized content without retaining cleartext in an idempotency response.
			return s.memoryRow(tx.QueryRow(ctx, `SELECT `+memoryColumns+` FROM memories WHERE id=$1 AND user_id=$2 AND status<>'revoked'`, mid, p.UserID), p.UserID)
		}
		var active bool
		err := tx.QueryRow(ctx, `SELECT status<>'revoked' AND version=$3 FROM memories WHERE id=$1 AND user_id=$2 FOR UPDATE`, mid, p.UserID, in.Version).Scan(&active)
		if err != nil {
			return nil, notFound(err)
		}
		if !active {
			return nil, fault.Conflict
		}
		var cipher []byte
		status := "revoked"
		if !remove {
			status = "active"
			cipher, err = s.seal(p.UserID, mid, "memory", []byte(body))
			if err != nil {
				return nil, err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE memories SET status=$3,origin=CASE WHEN $3='active' THEN 'user_explicit' ELSE origin END,
            content=$4,version=version+1 WHERE id=$1 AND user_id=$2`, mid, p.UserID, status, cipher)
		if err != nil {
			return nil, err
		}
		if err = s.invalidateMemory(ctx, tx, p.UserID); err != nil {
			return nil, err
		}
		out := Object{"id": mid, "version": in.Version + 1}
		if err = saveCommand(ctx, tx, p.UserID, scope, in.Key, input, out); err != nil {
			return nil, err
		}
		if remove {
			return out, nil
		}
		return s.memoryRow(tx.QueryRow(ctx, `SELECT `+memoryColumns+` FROM memories WHERE id=$1 AND user_id=$2`, mid, p.UserID), p.UserID)
	})
}
func (s *Service) invalidateMemory(ctx context.Context, tx pgx.Tx, owner string) error {
	// A user can quote a suggestion that used a preference even if the new
	// question did not select that preference directly in its own manifest.
	if err := stopQuotedRuns(ctx, tx, owner, nil); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT run_id::text FROM context_manifests WHERE user_id=$1`, owner)
	if err != nil {
		return err
	}
	runs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if err = timelineInvalidation(ctx, tx, owner, runs, timelineCancellation{Reason: "source_changed", OperationStates: []string{"awaiting_approval", "ready"}}); err != nil {
		return err
	}

	for _, q := range []string{
		`UPDATE user_control SET memory_epoch=memory_epoch+1 WHERE user_id=$1`,
		`DELETE FROM run_drafts WHERE user_id=$1`,
		`UPDATE candidates SET state='canceled',proposal=NULL WHERE user_id=$1
          AND state IN ('reviewing','pending_review','deferred')`,
		`UPDATE prepared_outputs SET state='suppressed',body=NULL WHERE user_id=$1 AND state IN ('pending','failed')
          AND run_id IN (SELECT run_id FROM candidates WHERE user_id=$1 AND state='canceled')`,
		`UPDATE model_steps SET result=NULL WHERE user_id=$1 AND run_id IN
          (SELECT run_id FROM conversation_runs WHERE user_id=$1 AND memory_epoch<(SELECT memory_epoch FROM user_control WHERE user_id=$1))`,
		`UPDATE prepared_outputs SET state='suppressed',body=NULL WHERE user_id=$1 AND state IN ('pending','failed') AND run_id IN (SELECT run_id FROM context_manifests WHERE user_id=$1)`,
		`UPDATE tool_operations SET state='canceled',version=version+1 WHERE user_id=$1 AND state IN ('awaiting_approval','ready') AND run_id IN (SELECT run_id FROM context_manifests WHERE user_id=$1)`,
		`UPDATE runs SET state='canceled',reason='memory_changed',version=version+1,lease_token=NULL
           WHERE id IN (SELECT run_id FROM context_manifests WHERE user_id=$1) AND state NOT IN ('succeeded','failed','canceled')`,
		`UPDATE jobs SET state='canceled' WHERE user_id=$1 AND run_id IN (SELECT run_id FROM context_manifests WHERE user_id=$1) AND state IN ('queued','leased')`,
		`UPDATE run_waits SET state='canceled' WHERE user_id=$1 AND run_id IN (SELECT run_id FROM context_manifests WHERE user_id=$1) AND state IN ('preparing','ready')`,
		`DELETE FROM run_slots WHERE run_id IN (SELECT run_id FROM context_manifests WHERE user_id=$1)`,
		`UPDATE model_steps SET result=NULL WHERE user_id=$1 AND run_id IN (SELECT run_id FROM context_manifests WHERE user_id=$1)`,
		`DELETE FROM checkpoints WHERE user_id=$1::text AND run_id IN (SELECT run_id::text FROM context_manifests WHERE user_id=$1::text::uuid)`,
	} {
		if _, err := tx.Exec(ctx, q, owner); err != nil {
			return err
		}
	}
	return nil
}
func (s *Service) selectContextMemories(ctx context.Context, tx pgx.Tx, owner, input string) ([]Memory, error) {
	rows, err := tx.Query(ctx, `SELECT `+memoryColumns+` FROM memories WHERE user_id=$1 AND status='active' AND origin='user_explicit' ORDER BY created_at DESC,id DESC LIMIT 64`, owner)
	if err != nil {
		return nil, err
	}
	type scored struct {
		Memory
		Score int
	}
	candidates := make([]scored, 0, 64)
	keywords := memoryKeywords(input)
	for rows.Next() {
		m, e := s.memoryRow(rows, owner)
		if e != nil {
			rows.Close()
			return nil, e
		}
		if len(m.Content) <= 2048 {
			normalized := strings.ToLower(m.Content)
			score := 0
			for term := range keywords {
				if strings.Contains(normalized, term) {
					score++
				}
			}
			if score > 0 {
				candidates = append(candidates, scored{Memory: m, Score: score})
			}
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Score > candidates[j].Score })
	if len(candidates) > 4 {
		candidates = candidates[:4]
	}

	output := make([]Memory, 0, len(candidates))
	for _, m := range candidates {
		output = append(output, m.Memory)
	}
	return output, nil
}

func recordContextMemory(ctx context.Context, tx pgx.Tx, l jobs.Lease, memory Memory) error {
	_, err := tx.Exec(ctx, `INSERT INTO context_manifests(run_id,user_id,memory_id,memory_version) VALUES($1,$2,$3,$4)
        ON CONFLICT(run_id,memory_id) DO NOTHING`, l.RunID, l.UserID, memory.ID, memory.Version)
	return err
}

func memoryKeywords(text string) map[string]struct{} {
	words := strings.FieldsFunc(strings.ToLower(text), func(c rune) bool { return !unicode.IsLetter(c) && !unicode.IsDigit(c) })
	keywords := map[string]struct{}{}
	for _, word := range words {
		if len(keywords) >= 64 {
			break
		}
		chars := []rune(word)
		if len(chars) < 2 {
			continue
		}
		if unicode.Is(unicode.Han, chars[0]) {
			for j := 1; j < len(chars) && len(keywords) < 64; j++ {
				keywords[string(chars[j-1:j+1])] = struct{}{}
			}
		} else if len(chars) >= 3 && len(chars) <= 48 {
			keywords[word] = struct{}{}
		}
	}
	return keywords
}

type memoryTool struct {
	s     *Service
	lease jobs.Lease
}

func (t *memoryTool) Info(context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{Name: "suggest_preference", Desc: "Suggest a non-sensitive preference as a candidate for the user's review. Do not store health data, addresses, secrets, or inferred facts as confirmed preferences.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{"content": {Type: schema.String, Required: true}})}, nil
}
func (t *memoryTool) InvokableRun(ctx context.Context, raw string, _ ...tool.Option) (string, error) {
	var in struct {
		Content string `json:"content"`
	}
	if json.Unmarshal([]byte(raw), &in) != nil || len(strings.TrimSpace(in.Content)) == 0 || len(in.Content) > 512 {
		return "The preference proposal is invalid.", nil
	}
	return withTx(ctx, t.s.pool, func(tx pgx.Tx) (string, error) {
		if _, err := auth.Lock(ctx, tx, t.lease.UserID, true); err != nil {
			return "", err
		}
		var mid, cid string
		err := tx.QueryRow(ctx, `SELECT m.id::text,cr.conversation_id::text FROM conversation_runs cr
            JOIN messages m ON m.id=cr.input_message_id AND m.body IS NOT NULL
            JOIN runs r ON r.id=cr.run_id JOIN jobs j ON j.id=r.active_job JOIN user_control u ON u.user_id=r.user_id
            WHERE cr.run_id=$1 AND cr.user_id=$2 AND m.role='user' AND j.lease_token=$3 AND
            j.state='leased' AND j.lease_until>now() AND r.state='running' AND r.auth_epoch=u.auth_epoch AND cr.memory_epoch=u.memory_epoch`,
			t.lease.RunID, t.lease.UserID, t.lease.Token).Scan(&mid, &cid)
		if err != nil {
			return "", notFound(err)
		}
		memory := id()
		blob, err := t.s.seal(t.lease.UserID, memory, "memory", []byte(in.Content))
		if err != nil {
			return "", err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO memories(id,user_id,content,origin,status,source_message_id,source_conversation_id)
            VALUES($1,$2,$3,'inference','candidate',$4,$5) ON CONFLICT(user_id,source_message_id) DO NOTHING`,
			memory, t.lease.UserID, blob, mid, cid)
		if err != nil {
			return "", err
		}
		if tag.RowsAffected() == 0 {
			return "A proposal already exists or was removed for that source.", nil
		}
		return "A candidate preference was recorded for review. It is not an active preference until the user confirms it.", nil
	})
}
