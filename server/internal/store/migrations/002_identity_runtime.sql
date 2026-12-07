CREATE TABLE users (
 id uuid PRIMARY KEY, email text, active boolean NOT NULL DEFAULT true,
 version bigint NOT NULL DEFAULT 1, created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE apple_identities (
 user_id uuid PRIMARY KEY REFERENCES users(id),
 subject text UNIQUE NOT NULL CHECK(octet_length(subject) BETWEEN 1 AND 255),
 refresh_token_ciphertext bytea CHECK(octet_length(refresh_token_ciphertext) <= 16384),
 state text NOT NULL CHECK(state IN ('active','revoked','deleting')),
 authorized_at_seconds bigint NOT NULL,
 last_event_at_seconds bigint NOT NULL DEFAULT 0
);
CREATE TABLE user_control (user_id uuid PRIMARY KEY REFERENCES users(id), auth_epoch bigint NOT NULL DEFAULT 1);
CREATE TABLE sessions (
 token_hash bytea PRIMARY KEY, user_id uuid NOT NULL REFERENCES users(id),
 expires_at timestamptz NOT NULL, revoked boolean NOT NULL DEFAULT false
);
CREATE INDEX sessions_user ON sessions(user_id);
CREATE TABLE devices (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES users(id), installation_id uuid NOT NULL,
 public_key bytea NOT NULL CHECK(octet_length(public_key)=32), registration_version bigint NOT NULL DEFAULT 1,
 active boolean NOT NULL DEFAULT true, created_session bytea NOT NULL,
 UNIQUE(user_id,installation_id)
);
CREATE TABLE device_challenges (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES users(id), device_id uuid REFERENCES devices(id),
 installation_id uuid NOT NULL, public_key bytea NOT NULL, nonce text NOT NULL,
 expires_at timestamptz NOT NULL, consumed boolean NOT NULL DEFAULT false,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX challenges_scope ON device_challenges(user_id,device_id,expires_at);
CREATE TABLE device_tokens (
 token_hash bytea PRIMARY KEY, device_id uuid NOT NULL REFERENCES devices(id),
 expires_at timestamptz NOT NULL, revoked boolean NOT NULL DEFAULT false
);
CREATE INDEX tokens_device ON device_tokens(device_id);
CREATE TABLE budgets (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES users(id), max_steps integer NOT NULL CHECK(max_steps BETWEEN 1 AND 32),
 steps_used integer NOT NULL DEFAULT 0, max_cost bigint NOT NULL CHECK(max_cost>0),
 used_cost bigint NOT NULL DEFAULT 0, reserved_cost bigint NOT NULL DEFAULT 0,
 CHECK(used_cost>=0 AND reserved_cost>=0)
);
CREATE TABLE runs (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES users(id), budget_id uuid NOT NULL REFERENCES budgets(id),
 aggregate_key text NOT NULL, profile text NOT NULL, state text NOT NULL CHECK(state IN ('queued','running','waiting_approval','waiting_device','waiting_result','retry_wait','succeeded','failed','canceled')),
 version bigint NOT NULL DEFAULT 1, auth_epoch bigint NOT NULL,
 origin_device uuid REFERENCES devices(id), device_version bigint,
 deadline timestamptz NOT NULL, lease_token uuid, active_job uuid,
 reason text NOT NULL DEFAULT '', result bytea, checkpoint_ref text,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(user_id,id)
);
CREATE TABLE run_slots (
 user_id uuid NOT NULL REFERENCES users(id), aggregate_key text NOT NULL,
 run_id uuid NOT NULL REFERENCES runs(id), PRIMARY KEY(user_id,aggregate_key)
);
CREATE TABLE jobs (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES users(id), run_id uuid REFERENCES runs(id),
 queue text NOT NULL CHECK(queue IN ('agent','control')), kind text NOT NULL,
 dedupe_key text NOT NULL, state text NOT NULL CHECK(state IN ('queued','leased','done','failed','canceled')),
 available_at timestamptz NOT NULL DEFAULT now(), deadline timestamptz NOT NULL,
 attempt integer NOT NULL DEFAULT 0, max_attempts integer NOT NULL DEFAULT 3,
 lease_token uuid, lease_until timestamptz, payload jsonb NOT NULL DEFAULT '{}',
 UNIQUE(user_id,dedupe_key)
);
ALTER TABLE runs ADD CONSTRAINT active_job_fk FOREIGN KEY(active_job) REFERENCES jobs(id);
CREATE INDEX jobs_ready ON jobs(queue,available_at) WHERE state IN ('queued','leased');
CREATE TABLE run_waits (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES users(id), run_id uuid NOT NULL REFERENCES runs(id),
 step_key text NOT NULL, state text NOT NULL CHECK(state IN ('preparing','ready','consumed','canceled')),
 wait_kind text NOT NULL CHECK(wait_kind IN ('approval','device','result')),
 checkpoint_ref text, interrupt_id text, UNIQUE(run_id,step_key)
);
CREATE TABLE resume_signals (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES users(id), wait_id uuid NOT NULL REFERENCES run_waits(id),
 payload_digest text NOT NULL, payload jsonb NOT NULL, consumed boolean NOT NULL DEFAULT false,
 created_at timestamptz NOT NULL DEFAULT now(), UNIQUE(wait_id)
);
CREATE TABLE model_steps (
 id uuid PRIMARY KEY, user_id uuid NOT NULL REFERENCES users(id), budget_id uuid NOT NULL REFERENCES budgets(id),
 run_id uuid NOT NULL REFERENCES runs(id), step_key text NOT NULL, lease_token uuid NOT NULL,
 reserved_cost bigint NOT NULL, actual_cost bigint, state text NOT NULL CHECK(state IN ('reserved','unknown','settled')),
 usage_digest text, result bytea, UNIQUE(budget_id,step_key)
);
