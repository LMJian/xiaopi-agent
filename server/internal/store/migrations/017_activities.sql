CREATE INDEX conversation_runs_activity ON conversation_runs(user_id,created_at DESC,run_id DESC);
CREATE INDEX displayed_message_receipts ON message_receipts(user_id,message_id,message_version) WHERE stage='displayed';
