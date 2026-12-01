ALTER TABLE candidates ADD COLUMN evidence_digest bytea NOT NULL CHECK(octet_length(evidence_digest)=32);
CREATE TABLE proactive_evidence_publications (
 user_id uuid NOT NULL,
 task_id uuid NOT NULL,
 evidence_digest bytea NOT NULL CHECK(octet_length(evidence_digest)=32),
 expires_at timestamptz NOT NULL,
 PRIMARY KEY(user_id,task_id,evidence_digest),
 FOREIGN KEY(user_id,task_id) REFERENCES tasks(user_id,id)
);
CREATE INDEX proactive_evidence_expiry ON proactive_evidence_publications(expires_at);
