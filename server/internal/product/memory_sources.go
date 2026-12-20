package product

import (
	"context"

	"github.com/jackc/pgx/v5"
	"personal-agent/server/internal/fault"
)

type MemoryReference struct {
	ID      string `json:"memory_id"`
	Version int64  `json:"memory_version"`
	Content string `json:"content"`
}

type MemoryReferences struct {
	Items          []MemoryReference `json:"items"`
	HasUnavailable bool              `json:"has_unavailable"`
}

func (s *Service) MessageMemoryReferences(ctx context.Context, p Session, conversation, message string) (MemoryReferences, error) {
	var out MemoryReferences
	if !isID(conversation) || !isID(message) {
		return out, fault.NotFound
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	if err = checkReadSession(ctx, tx, p); err != nil {
		return out, err
	}
	// A publication itself advances the topic version. Check for permission
	// changes after the message instead of hiding all but the newest suggestion.
	var run string
	var allowed bool
	err = tx.QueryRow(ctx, `SELECT r.id::text,
	    (r.profile=$4 AND EXISTS(SELECT 1 FROM messages input WHERE input.id=cr.input_message_id
	        AND input.user_id=m.user_id AND input.conversation_id=m.conversation_id AND input.role='user' AND input.body IS NOT NULL))
	    OR (r.profile=$5 AND EXISTS(
	        SELECT 1 FROM candidates c JOIN tasks t ON t.id=c.task_id AND t.user_id=c.user_id
	        JOIN topic_settings s ON s.task_id=t.id AND s.user_id=t.user_id
	        JOIN task_timeline_events published ON published.task_id=t.id AND published.user_id=t.user_id
	            AND published.event_key='message:'||m.id::text||':'||m.version::text AND published.run_id=r.id
	        WHERE c.message_id=m.id AND c.run_id=r.id AND c.user_id=m.user_id AND c.state='published'
	            AND t.conversation_id=m.conversation_id AND t.topic_key=$6 AND t.intent_state='active'
	            AND t.expires_at>now() AND 'memories.user_explicit'=ANY(s.data_scopes)
	            AND NOT EXISTS(SELECT 1 FROM task_timeline_events change WHERE change.user_id=t.user_id
	                AND change.task_id=t.id AND change.seq>published.seq AND change.reason='permission_changed')))
	    FROM messages m JOIN conversation_runs cr ON cr.run_id=m.source_run_id AND cr.user_id=m.user_id AND cr.conversation_id=m.conversation_id
	    JOIN runs r ON r.id=cr.run_id AND r.user_id=cr.user_id
	    WHERE m.user_id=$1 AND m.conversation_id=$2 AND m.id=$3 AND m.role='assistant' AND m.body IS NOT NULL`,
		p.UserID, conversation, message, mainProfile, proactiveProfile, topicKey).Scan(&run, &allowed)
	if err != nil {
		return out, notFound(err)
	}
	// A missing join reports only that a reference is unavailable. Never replace
	// the historical version with today's content or expose its identifier.
	rows, err := tx.Query(ctx, `SELECT cm.memory_id::text,cm.memory_version,m.content
	    FROM context_manifests cm LEFT JOIN memories m ON $3 AND m.id=cm.memory_id AND m.user_id=cm.user_id
	        AND m.version=cm.memory_version AND m.origin='user_explicit' AND m.status='active'
	        AND EXISTS(SELECT 1 FROM messages src WHERE src.id=m.source_message_id AND src.user_id=m.user_id
	            AND src.conversation_id=m.source_conversation_id AND src.role='user' AND src.body IS NOT NULL)
	    WHERE cm.user_id=$1 AND cm.run_id=$2 ORDER BY cm.memory_id LIMIT 4`, p.UserID, run, allowed)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	out.Items = []MemoryReference{}
	for rows.Next() {
		var ref MemoryReference
		var body []byte
		if err = rows.Scan(&ref.ID, &ref.Version, &body); err != nil {
			return MemoryReferences{}, err
		}
		if body == nil {
			out.HasUnavailable = true
			continue
		}
		content, err := s.open(p.UserID, ref.ID, "memory", body)
		if err != nil {
			return MemoryReferences{}, err
		}
		ref.Content = string(content)
		out.Items = append(out.Items, ref)
	}
	if err = rows.Err(); err != nil {
		return MemoryReferences{}, err
	}
	return out, tx.Commit(ctx)
}

func (s *Service) MemorySources(ctx context.Context, p Session, memory string) (Object, error) {
	if !isID(memory) {
		return nil, notFound(pgx.ErrNoRows)
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err = checkReadSession(ctx, tx, p); err != nil {
		return nil, err
	}
	var version int64
	var origin, conversation, message string
	err = tx.QueryRow(ctx, `SELECT version,origin,source_conversation_id::text,source_message_id::text FROM memories WHERE user_id=$1 AND id=$2 AND status<>'revoked'`, p.UserID, memory).Scan(&version, &origin, &conversation, &message)
	if err != nil {
		return nil, notFound(err)
	}
	var available bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM messages m JOIN conversations c ON c.id=m.conversation_id AND c.user_id=m.user_id WHERE m.user_id=$1 AND m.conversation_id=$2 AND m.id=$3 AND m.role='user' AND m.body IS NOT NULL)`, p.UserID, conversation, message).Scan(&available)
	if err != nil {
		return nil, err
	}
	source := Object{"kind": "message", "availability": "unavailable"}
	if available {
		source["availability"] = "available"
		source["conversation_id"] = conversation
		source["message_id"] = message
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return Object{"memory_id": memory, "memory_version": version, "origin": origin, "items": []Object{source}}, nil
}
