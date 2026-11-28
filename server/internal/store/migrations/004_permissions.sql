CREATE TABLE tool_operations (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id),
 run_id uuid REFERENCES runs(id),
 wait_id uuid UNIQUE REFERENCES run_waits(id),
 device_id uuid REFERENCES devices(id),
 registration_version bigint,
 auth_epoch bigint NOT NULL,
 action text NOT NULL,
 arguments bytea,
 arguments_digest text NOT NULL,
 state text NOT NULL CHECK(state IN ('proposed','awaiting_approval','ready','executing','succeeded','failed','unknown','canceled')),
 version bigint NOT NULL DEFAULT 1,
 disputed boolean NOT NULL DEFAULT false,
 result_provenance text NOT NULL DEFAULT 'none',
 result bytea,
 expires_at timestamptz NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX tool_operations_owner ON tool_operations(user_id,state,expires_at);
CREATE TABLE approvals (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id),
 operation_id uuid UNIQUE NOT NULL REFERENCES tool_operations(id),
 version bigint NOT NULL DEFAULT 1,
 state text NOT NULL CHECK(state IN ('pending','approved','denied','expired','canceled')),
 expires_at timestamptz NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX approvals_owner ON approvals(user_id,state,created_at DESC);
CREATE TABLE device_commands (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id),
 device_id uuid NOT NULL REFERENCES devices(id),
 operation_id uuid UNIQUE NOT NULL REFERENCES tool_operations(id),
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX device_commands_inbox ON device_commands(user_id,device_id,created_at);
