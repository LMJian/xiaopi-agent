-- A digest freezes the upper message boundary, never a second copy of the source text.
-- A NULL history_floor permanently invalidates that source after a history clear.
CREATE TABLE conversation_digest_sources (
 user_id uuid NOT NULL,
 conversation_id uuid NOT NULL,
 source_id uuid NOT NULL,
 position smallint NOT NULL CHECK (position BETWEEN 1 AND 3),
 through_seq bigint NOT NULL CHECK (through_seq > 0),
 history_floor bigint CHECK (history_floor >= 0 AND history_floor < through_seq),
 PRIMARY KEY (conversation_id,source_id),
 UNIQUE (conversation_id,position),
 FOREIGN KEY (user_id,conversation_id) REFERENCES conversations(user_id,id),
 FOREIGN KEY (user_id,source_id) REFERENCES conversations(user_id,id),
 CHECK (source_id <> conversation_id)
);
CREATE INDEX digest_by_source ON conversation_digest_sources(user_id,source_id);
ALTER TABLE conversation_runs ADD COLUMN digest_session_hash bytea;
CREATE INDEX digest_by_owner ON conversation_runs(user_id,conversation_id) WHERE digest_session_hash IS NOT NULL;
