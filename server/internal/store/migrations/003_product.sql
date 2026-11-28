CREATE TABLE conversations (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id),
 event_seq bigint NOT NULL DEFAULT 0,
 context_version bigint NOT NULL DEFAULT 0,
 history_floor bigint NOT NULL DEFAULT 0,
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(user_id,id)
);
CREATE INDEX conversations_owner ON conversations(user_id,created_at DESC,id DESC);
CREATE TABLE conversation_runs (
 run_id uuid PRIMARY KEY REFERENCES runs(id),
 user_id uuid NOT NULL,
 conversation_id uuid NOT NULL,
 input_message_id uuid,
 context_version bigint NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(user_id,conversation_id) REFERENCES conversations(user_id,id)
);
CREATE TABLE messages (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL,
 conversation_id uuid NOT NULL,
 client_message_id uuid,
 role text NOT NULL CHECK(role IN ('user','assistant')),
 source_run_id uuid REFERENCES runs(id),
 reply_to uuid,
 seq bigint NOT NULL,
 version bigint NOT NULL DEFAULT 1,
 body bytea,
 content_digest bytea,
 created_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(user_id,conversation_id) REFERENCES conversations(user_id,id),
 UNIQUE(conversation_id,seq),
 UNIQUE(conversation_id,client_message_id)
);
CREATE UNIQUE INDEX assistant_message_by_run ON messages(source_run_id) WHERE role='assistant';
CREATE TABLE conversation_events (
 user_id uuid NOT NULL,
 conversation_id uuid NOT NULL,
 seq bigint NOT NULL,
 kind text NOT NULL,
 payload jsonb NOT NULL DEFAULT '{}',
 created_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(user_id,conversation_id) REFERENCES conversations(user_id,id),
 PRIMARY KEY(conversation_id,seq)
);
CREATE TABLE prepared_outputs (
 run_id uuid PRIMARY KEY REFERENCES conversation_runs(run_id),
 user_id uuid NOT NULL REFERENCES users(id),
 body bytea,
 state text NOT NULL CHECK(state IN ('pending','committed','failed','suppressed')),
 deadline timestamptz NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE product_commands (
 user_id uuid NOT NULL REFERENCES users(id),
 scope text NOT NULL,
 key uuid NOT NULL,
 digest bytea NOT NULL,
 response jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(user_id,scope,key)
);
CREATE TABLE tasks (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL,
 conversation_id uuid NOT NULL,
 origin_device_id uuid REFERENCES devices(id),
 creation_operation_id uuid NOT NULL,
 topic_key text,
 kind text NOT NULL CHECK(kind IN ('one_off','event','proactive_topic')),
 goal_kind text NOT NULL CHECK(goal_kind IN ('action','notify','proactive_topic')),
 instruction bytea,
 intent_state text NOT NULL DEFAULT 'active' CHECK(intent_state IN ('active','paused','canceled')),
 lifecycle_state text NOT NULL DEFAULT 'open' CHECK(lifecycle_state IN ('open','completed','expired')),
 version bigint NOT NULL DEFAULT 1,
 active_run_id uuid REFERENCES runs(id),
 expires_at timestamptz NOT NULL,
 max_delay_ms bigint NOT NULL DEFAULT 900000 CHECK(max_delay_ms>0),
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(user_id,id), UNIQUE(user_id,creation_operation_id), UNIQUE(user_id,topic_key),
 FOREIGN KEY(user_id,conversation_id) REFERENCES conversations(user_id,id)
);
CREATE INDEX tasks_owner_created ON tasks(user_id,created_at DESC,id DESC);
CREATE TABLE task_occurrences (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL,
 task_id uuid NOT NULL,
 trigger_key text NOT NULL,
 trigger_version bigint NOT NULL,
 window_key text NOT NULL,
 state text NOT NULL CHECK(state IN ('claimed','running','succeeded','failed','canceled')),
 run_id uuid REFERENCES runs(id),
 deadline timestamptz NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 FOREIGN KEY(user_id,task_id) REFERENCES tasks(user_id,id),
 UNIQUE(task_id,trigger_key,trigger_version,window_key)
);
