ALTER TABLE users ALTER COLUMN email DROP NOT NULL;
ALTER TABLE users DROP CONSTRAINT users_email_key;
ALTER TABLE users DROP COLUMN password_salt, DROP COLUMN password_hash, DROP COLUMN failed_logins, DROP COLUMN locked_until;
CREATE TABLE apple_identities (
 user_id uuid PRIMARY KEY REFERENCES users(id),
 subject text UNIQUE NOT NULL CHECK(octet_length(subject) BETWEEN 1 AND 255),
 refresh_token_ciphertext bytea CHECK(octet_length(refresh_token_ciphertext) <= 16384),
 state text NOT NULL CHECK(state IN ('active','revoked','deleting')),
 authorized_at_seconds bigint NOT NULL,
 last_event_at_seconds bigint NOT NULL DEFAULT 0
);
