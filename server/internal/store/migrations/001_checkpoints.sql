-- Runtime account may read/write this table; only the migration account runs DDL.
CREATE TABLE checkpoints (
 user_id text NOT NULL,
 run_id text NOT NULL,
 checkpoint_id text NOT NULL,
 checkpoint_schema_version integer NOT NULL CHECK (checkpoint_schema_version = 1),
 agent_profile_version text NOT NULL,
 eino_version text NOT NULL,
 encrypted_payload bytea NOT NULL CHECK (octet_length(encrypted_payload) <= 1048604),
 updated_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY (user_id, run_id, checkpoint_id)
);
