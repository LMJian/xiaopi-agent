package product

import (
	"context"

	"github.com/jackc/pgx/v5"
)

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
