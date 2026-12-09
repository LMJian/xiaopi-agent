ALTER TABLE tasks DROP CONSTRAINT tasks_kind_check;
ALTER TABLE tasks ADD CONSTRAINT tasks_kind_check CHECK(kind IN ('one_off','event','proactive_topic','scheduled'));
ALTER TABLE watches ADD COLUMN effective_from timestamptz NOT NULL DEFAULT now();

CREATE TABLE task_schedules (
 user_id uuid NOT NULL,
 task_id uuid PRIMARY KEY,
 time_zone text NOT NULL,
 first_fire_at timestamptz NOT NULL,
 next_fire_at timestamptz,
 recurrence text NOT NULL CHECK(recurrence IN ('once','daily','weekdays')),
 FOREIGN KEY(user_id,task_id) REFERENCES tasks(user_id,id),
 CHECK(next_fire_at IS NULL OR next_fire_at>=first_fire_at)
);
CREATE INDEX task_schedules_due ON task_schedules(next_fire_at,task_id) WHERE next_fire_at IS NOT NULL;

CREATE TABLE goal_progress_config (
 user_id uuid NOT NULL,
 goal_id uuid PRIMARY KEY,
 title bytea NOT NULL,
 weekly_target integer NOT NULL CHECK(weekly_target BETWEEN 1 AND 30),
 UNIQUE(user_id,goal_id),
 FOREIGN KEY(user_id,goal_id) REFERENCES goals(user_id,id)
);

CREATE TABLE goal_progress_tasks (
 user_id uuid NOT NULL,
 goal_id uuid NOT NULL,
 task_id uuid NOT NULL,
 linked_at timestamptz NOT NULL DEFAULT now(),
 PRIMARY KEY(goal_id,task_id),
 FOREIGN KEY(user_id,goal_id) REFERENCES goal_progress_config(user_id,goal_id),
 FOREIGN KEY(user_id,task_id) REFERENCES tasks(user_id,id)
);
CREATE INDEX goal_progress_tasks_by_task ON goal_progress_tasks(user_id,task_id,goal_id);

CREATE TABLE goal_progress_entries (
 id uuid PRIMARY KEY,
 user_id uuid NOT NULL,
 goal_id uuid NOT NULL,
 week_no integer NOT NULL,
 source text NOT NULL CHECK(source IN ('manual','task')),
 occurred_at timestamptz NOT NULL,
 task_id uuid,
 occurrence_id uuid REFERENCES task_occurrences(id),
 FOREIGN KEY(user_id,goal_id) REFERENCES goal_progress_config(user_id,goal_id),
 FOREIGN KEY(goal_id,week_no) REFERENCES goal_review_windows(goal_id,week_no),
 FOREIGN KEY(user_id,task_id) REFERENCES tasks(user_id,id),
 UNIQUE(goal_id,occurrence_id),
 CHECK((source='task')=(task_id IS NOT NULL AND occurrence_id IS NOT NULL)),
 CHECK((task_id IS NULL)=(occurrence_id IS NULL))
);
CREATE INDEX goal_progress_entries_week ON goal_progress_entries(goal_id,week_no,occurred_at,id);
