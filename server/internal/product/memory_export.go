package product

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/fault"
)

const memoryExportLimit = 256 * 1024

type ExportMemories struct {
	IDs []string `json:"memory_ids,omitempty"`
}
type exportMemory struct {
	id      string
	version int64
	content []byte
	origin  string
}

func (s *Service) ExportMemories(ctx context.Context, p Session, in ExportMemories) ([]byte, error) {
	selected := make([]string, 0, len(in.IDs))
	seen := map[string]bool{}
	for _, memory := range in.IDs {
		if !isID(memory) {
			return nil, fault.NotFound
		}
		memory = strings.ToLower(memory)
		if !seen[memory] {
			seen[memory] = true
			selected = append(selected, memory)
		}
	}
	if len(selected) > 100 {
		return nil, fault.New(413, "export_limit_exceeded")
	}
	return withTx(ctx, s.pool, func(tx pgx.Tx) ([]byte, error) {
		if _, err := s.auth.CheckUserTx(ctx, tx, p); err != nil {
			return nil, err
		}
		rows, err := tx.Query(ctx, `SELECT id::text,version,content,origin FROM memories WHERE user_id=$1 AND status='active' AND origin='user_explicit' AND (cardinality($2::uuid[])=0 OR id=ANY($2::uuid[])) ORDER BY created_at,id LIMIT 101`, p.UserID, selected)
		if err != nil {
			return nil, err
		}
		memories, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (exportMemory, error) {
			var m exportMemory
			err := row.Scan(&m.id, &m.version, &m.content, &m.origin)
			return m, err
		})
		if err != nil {
			return nil, err
		}
		if len(selected) > 0 && len(memories) != len(selected) {
			return nil, fault.NotFound
		}
		if len(memories) > 100 {
			return nil, fault.New(413, "export_limit_exceeded")
		}
		var now time.Time
		if err = tx.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
			return nil, err
		}
		var out strings.Builder
		if err = exportAppend(&out, fmt.Sprintf("# 小皮已确认记忆\n\n导出时间 %s\n\n当前内容以最新确认版本为准。这是导出时的副本，后续更改不会同步到此文件。\n\n共 %d 条已确认记忆。\n", now.UTC().Format(time.RFC3339), len(memories))); err != nil {
			return nil, err
		}
		for index, m := range memories {
			plain, err := s.open(p.UserID, m.id, "memory", m.content)
			if err != nil {
				return nil, err
			}
			if !utf8.Valid(plain) {
				return nil, fault.New(503, "export_encoding_failed")
			}
			fence := exportFence(plain)
			if err = exportAppend(&out, fmt.Sprintf("\n## 记忆 %d\n\n来源类别 用户明确确认\n\n版本 %d\n\n%splaintext\n", index+1, m.version, fence)); err != nil {
				return nil, err
			}
			if err = exportAppend(&out, string(plain)); err != nil {
				return nil, err
			}
			if err = exportAppend(&out, "\n"+fence+"\n"); err != nil {
				return nil, err
			}
		}
		return []byte(out.String()), nil
	})
}
func exportAppend(out *strings.Builder, value string) error {
	if len(value) > memoryExportLimit-out.Len() {
		return fault.New(413, "export_limit_exceeded")
	}
	out.WriteString(value)
	return nil
}
func exportFence(plain []byte) string {
	longest, current := 0, 0
	for _, b := range plain {
		if b == '`' {
			current++
			if current > longest {
				longest = current
			}
		} else {
			current = 0
		}
	}
	length := longest + 1
	if length < 3 {
		length = 3
	}
	return strings.Repeat("`", length)
}
