-- Who is a member of which workspace, by address, for the list of workspaces that a person sees after signing in. It opens
-- nothing: a workspace asks its own members at each sign-in.
-- Hand-written (not entities): only package lifecycle touches these rows.

CREATE TABLE IF NOT EXISTS "tm"."tm_memberships" (
    tenant_id uuid NOT NULL,
    email varchar(320) NOT NULL,
    state varchar(20) NOT NULL,
    PRIMARY KEY (tenant_id, email)
);

CREATE INDEX IF NOT EXISTS tm_memberships_email_idx ON "tm"."tm_memberships" (email);

-- When each workspace last said who its members are, by the clock of its own database.
CREATE TABLE IF NOT EXISTS "tm"."tm_membership_reports" (
    tenant_id uuid PRIMARY KEY,
    reported_at timestamptz NOT NULL
);

-- Who made a workspace after signing in, to limit how many a person makes.
CREATE TABLE IF NOT EXISTS "tm"."tm_workspace_makers" (
    tenant_id uuid PRIMARY KEY,
    email varchar(320) NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS tm_workspace_makers_email_idx ON "tm"."tm_workspace_makers" (email, created_at);
