ALTER TABLE conversation_runs ADD COLUMN occurrence_id uuid REFERENCES task_occurrences(id);
ALTER TABLE conversation_runs ADD COLUMN task_version bigint;
ALTER TABLE devices ADD COLUMN listener_revision bigint NOT NULL DEFAULT 0;
ALTER TABLE devices ADD COLUMN listener_receipt_seq bigint NOT NULL DEFAULT 0;
ALTER TABLE devices ADD COLUMN listener_receipt_digest bytea;
CREATE TABLE watches (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id),
 device_id uuid NOT NULL REFERENCES devices(id),
 watch_key text NOT NULL,
 rule jsonb NOT NULL,
 evaluation_revision bigint NOT NULL,
 state text NOT NULL DEFAULT 'blocked' CHECK(state IN ('running','blocked','failed','stopped')),
 active boolean NOT NULL DEFAULT true,
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(device_id,watch_key,evaluation_revision)
);
CREATE UNIQUE INDEX active_watch_key ON watches(device_id,watch_key) WHERE active;
CREATE TABLE subscriptions (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id),
 task_id uuid NOT NULL UNIQUE REFERENCES tasks(id),
 watch_id uuid NOT NULL REFERENCES watches(id),
 generation bigint NOT NULL DEFAULT 1,
 active_from_revision bigint NOT NULL,
 state text NOT NULL CHECK(state IN ('pending_config','active','blocked','retired')),
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX subscription_watch ON subscriptions(watch_id,state);
CREATE TABLE listener_configs (
 user_id uuid NOT NULL REFERENCES users(id),
 device_id uuid NOT NULL REFERENCES devices(id),
 revision bigint NOT NULL,
 config_digest text NOT NULL,
 snapshot jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(device_id,revision)
);
CREATE TABLE events (
 user_id uuid NOT NULL REFERENCES users(id),
 device_id uuid NOT NULL REFERENCES devices(id),
 id uuid NOT NULL,
 watch_id uuid NOT NULL REFERENCES watches(id),
 config_revision bigint NOT NULL,
 occurred_at timestamptz NOT NULL,
 window_key text NOT NULL,
 body_digest bytea NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(device_id,id)
);
CREATE TABLE event_dispatches (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id),
 event_id uuid NOT NULL,
 device_id uuid NOT NULL,
 subscription_id uuid NOT NULL REFERENCES subscriptions(id),
 generation bigint NOT NULL,
 task_version bigint NOT NULL,
 state text NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','dispatched','skipped')),
 created_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(device_id,event_id) REFERENCES events(device_id,id),
 UNIQUE(device_id,event_id,subscription_id,generation)
);
