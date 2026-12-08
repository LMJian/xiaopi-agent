CREATE TABLE calendar_drafts (
 user_id uuid NOT NULL,
 conversation_id uuid NOT NULL,
 source_message_id uuid NOT NULL REFERENCES messages(id),
 version bigint NOT NULL CHECK (version > 0),
 payload bytea NOT NULL,
 expires_at timestamptz NOT NULL,
 PRIMARY KEY (user_id,conversation_id),
 FOREIGN KEY (user_id,conversation_id) REFERENCES conversations(user_id,id)
);
CREATE INDEX calendar_drafts_expiry ON calendar_drafts(expires_at,user_id,conversation_id);
ALTER TABLE conversation_runs ADD COLUMN retry_of_run_id uuid UNIQUE REFERENCES conversation_runs(run_id);
ALTER TABLE event_dispatches ADD COLUMN run_id uuid REFERENCES runs(id);
ALTER TABLE event_dispatches ADD COLUMN updated_at timestamptz NOT NULL DEFAULT now();
CREATE INDEX event_dispatches_latest ON event_dispatches(subscription_id,created_at DESC,id DESC);
