-- Pending self-service signups: nothing of the person exists in any tenant until they confirm.
-- Hand-written (not an entity): rows are only ever touched by the signup package.

CREATE TABLE IF NOT EXISTS "tm"."tm_signups" (
    token_hash bytea PRIMARY KEY,
    email varchar(320) NOT NULL,
    tenant_name varchar(200) NOT NULL,
    display_name varchar(200),
    password_hash text NOT NULL,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS tm_signups_email_idx ON "tm"."tm_signups" (lower(email), created_at);
