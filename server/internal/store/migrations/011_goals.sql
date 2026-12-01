CREATE TABLE goals (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL REFERENCES users(id),
 conversation_id uuid NOT NULL,
 kind text NOT NULL CHECK(kind='weekly_review'),
 version bigint NOT NULL DEFAULT 1 CHECK(version>0),
 state text NOT NULL CHECK(state IN ('active','paused','completed','canceled')),
 time_zone text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 UNIQUE(user_id,id),
 FOREIGN KEY(user_id,conversation_id) REFERENCES conversations(user_id,id)
);
CREATE UNIQUE INDEX goals_unfinished_owner ON goals(user_id) WHERE state IN ('active','paused');
CREATE TABLE goal_review_windows (
 goal_id uuid NOT NULL,
 user_id uuid NOT NULL,
 week_no integer NOT NULL CHECK(week_no BETWEEN 1 AND 4),
 starts_at timestamptz NOT NULL,
 ends_at timestamptz NOT NULL,
 due_at timestamptz NOT NULL,
 deadline timestamptz NOT NULL,
 state text NOT NULL DEFAULT 'scheduled' CHECK(state IN ('scheduled','running','prepared','reported','silent','failed','skipped')),
 reason text,
 run_id uuid UNIQUE REFERENCES runs(id),
 run_goal_version bigint,
 evidence_digest bytea CHECK(evidence_digest IS NULL OR octet_length(evidence_digest)=32),
 message_id uuid REFERENCES messages(id),
 PRIMARY KEY(goal_id,week_no),
 FOREIGN KEY(user_id,goal_id) REFERENCES goals(user_id,id),
 CHECK(starts_at<ends_at AND ends_at<=due_at AND due_at<deadline),
 CHECK((run_id IS NULL)=(run_goal_version IS NULL))
);
CREATE UNIQUE INDEX goal_one_active_window ON goal_review_windows(goal_id) WHERE state IN ('running','prepared');
CREATE INDEX goal_windows_due ON goal_review_windows(due_at,goal_id) WHERE state IN ('scheduled','running','prepared');
ALTER TABLE tasks ADD COLUMN review_ready_at timestamptz;
ALTER TABLE tasks ADD COLUMN review_ready_message_id uuid REFERENCES messages(id);
ALTER TABLE tasks ADD CONSTRAINT task_review_ready_pair CHECK((review_ready_at IS NULL)=(review_ready_message_id IS NULL));
CREATE INDEX tasks_review_ready ON tasks(user_id,review_ready_at,id) WHERE review_ready_at IS NOT NULL;
