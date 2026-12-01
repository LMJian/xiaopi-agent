ALTER TABLE conversation_runs ADD COLUMN target_task_id uuid;
ALTER TABLE conversation_runs ADD COLUMN task_continuation_mode text;
ALTER TABLE conversation_runs ADD CONSTRAINT conversation_task_owner FOREIGN KEY(user_id,target_task_id) REFERENCES tasks(user_id,id);
ALTER TABLE conversation_runs ADD CONSTRAINT conversation_continuation_pair CHECK((target_task_id IS NULL AND task_continuation_mode IS NULL) OR (target_task_id IS NOT NULL AND task_continuation_mode IN ('review','revise')));
ALTER TABLE task_occurrences ADD COLUMN operation_id uuid REFERENCES tool_operations(id);
CREATE UNIQUE INDEX task_occurrence_operation ON task_occurrences(operation_id) WHERE operation_id IS NOT NULL;
CREATE INDEX task_occurrences_latest ON task_occurrences(task_id,created_at DESC,id DESC);
