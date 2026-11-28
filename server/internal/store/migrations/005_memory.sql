ALTER TABLE user_control ADD COLUMN memory_epoch bigint NOT NULL DEFAULT 0;
ALTER TABLE conversation_runs ADD COLUMN memory_epoch bigint NOT NULL DEFAULT 0;
CREATE TABLE memories (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id),
 content bytea,
 origin text NOT NULL CHECK(origin IN ('user_explicit','verified_operation','inference')),
 status text NOT NULL CHECK(status IN ('active','candidate','revoked')),
 version bigint NOT NULL DEFAULT 1,
 source_message_id uuid NOT NULL REFERENCES messages(id),
 source_conversation_id uuid NOT NULL REFERENCES conversations(id),
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(user_id,source_message_id)
);
CREATE INDEX memories_owner_visible ON memories(user_id,status,created_at);
CREATE TABLE context_manifests (
 run_id uuid NOT NULL REFERENCES runs(id),
 user_id uuid NOT NULL REFERENCES users(id),
 memory_id uuid NOT NULL REFERENCES memories(id),
 memory_version bigint NOT NULL,
 PRIMARY KEY(run_id,memory_id)
);
