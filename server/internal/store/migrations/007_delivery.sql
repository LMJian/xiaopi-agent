CREATE SEQUENCE notification_token_version;
CREATE TABLE notification_tokens (
 device_id uuid PRIMARY KEY REFERENCES devices(id) ON DELETE CASCADE,
 user_id uuid NOT NULL REFERENCES users(id),
 token_cipher bytea NOT NULL,
 token_digest bytea NOT NULL,
 environment text NOT NULL CHECK(environment IN ('sandbox','production')),
 app_version text NOT NULL,
 version bigint NOT NULL DEFAULT 1,
 updated_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE notifications (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id),
 message_id uuid NOT NULL REFERENCES messages(id),
 device_id uuid NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
 token_version bigint NOT NULL,
 state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','accepted','failed','suppressed')),
 deadline timestamptz NOT NULL,
 UNIQUE(message_id,device_id)
);
CREATE TABLE message_receipts (
 user_id uuid NOT NULL REFERENCES users(id),
 device_id uuid NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
 message_id uuid NOT NULL REFERENCES messages(id),
 message_version bigint NOT NULL,
 stage text NOT NULL CHECK(stage IN ('stored','displayed')),
 observed_at timestamptz NOT NULL,
 recorded_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(device_id,message_id,message_version,stage)
);
CREATE TABLE topic_settings (
 task_id uuid PRIMARY KEY REFERENCES tasks(id),
 user_id uuid NOT NULL REFERENCES users(id),
 grant_id uuid NOT NULL UNIQUE,
 data_scopes text[] NOT NULL,
 time_zone text NOT NULL,
 cooldown_seconds integer NOT NULL,
 quiet_start text NOT NULL DEFAULT '',
 quiet_end text NOT NULL DEFAULT '',
 next_due timestamptz NOT NULL,
 last_publish timestamptz
);
CREATE INDEX topic_due ON topic_settings(next_due);
CREATE TABLE candidates (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id),
 run_id uuid NOT NULL REFERENCES runs(id) UNIQUE,
 task_id uuid NOT NULL REFERENCES tasks(id),
 task_version bigint NOT NULL,
 context_version bigint NOT NULL,
 memory_epoch bigint NOT NULL,
 state text NOT NULL CHECK(state IN ('pending_review','reviewing','published','suppressed','deferred','expired','canceled')),
 deadline timestamptz NOT NULL,
 proposal bytea,
 message_id uuid REFERENCES messages(id)
);
CREATE TABLE review_decisions (
 candidate_id uuid NOT NULL REFERENCES candidates(id),
 review_round integer NOT NULL,
 decision text NOT NULL CHECK(decision IN ('send','suppress','defer')),
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(candidate_id,review_round)
);
ALTER TABLE tool_operations ADD COLUMN resolution_note bytea;
CREATE UNIQUE INDEX candidate_message ON candidates(message_id) WHERE message_id IS NOT NULL;
CREATE TABLE run_drafts (
 run_id uuid PRIMARY KEY REFERENCES conversation_runs(run_id),
 user_id uuid NOT NULL REFERENCES users(id),
 version bigint NOT NULL,
 fragment_seq bigint NOT NULL,
 body bytea
);
CREATE TABLE draft_fragments (
 run_id uuid NOT NULL REFERENCES run_drafts(run_id) ON DELETE CASCADE,
 draft_version bigint NOT NULL,
 fragment_seq bigint NOT NULL,
 body bytea NOT NULL,
 PRIMARY KEY(run_id,draft_version,fragment_seq)
);
