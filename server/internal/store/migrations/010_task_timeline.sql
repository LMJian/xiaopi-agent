ALTER TABLE tasks ADD COLUMN timeline_seq bigint NOT NULL DEFAULT 0 CHECK(timeline_seq>=0);
CREATE TABLE task_timeline_events (
 user_id uuid NOT NULL,
 task_id uuid NOT NULL,
 seq bigint NOT NULL CHECK(seq>0),
 event_key text NOT NULL CHECK(length(event_key) BETWEEN 1 AND 160),
 kind text NOT NULL CHECK(length(kind) BETWEEN 1 AND 48),
 recorded_at timestamptz NOT NULL DEFAULT now(),
 reason text NOT NULL DEFAULT '' CHECK(reason IN ('','user_request','permission_changed','cooldown_changed','deadline','approved','denied','expired','succeeded','failed','canceled','unknown','disputed','confirmed_done','confirmed_not_done','uncertain','accepted','suppressed','execution_failed','budget_exhausted','result_unresolved','user_canceled','expired_or_revoked','deadline_or_attempts','task_changed','source_changed','identity_revoked')),
 occurrence_id uuid,
 run_id uuid,
 operation_id uuid,
 message_id uuid,
 PRIMARY KEY(user_id,task_id,seq),
 UNIQUE(user_id,task_id,event_key),
 FOREIGN KEY(user_id,task_id) REFERENCES tasks(user_id,id)
);
