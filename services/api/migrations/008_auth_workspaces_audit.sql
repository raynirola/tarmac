-- Phase 4a: users, sessions, API tokens, workspace members and roles, invitations, audit log.

ALTER TABLE workspaces ADD COLUMN name text NOT NULL DEFAULT '';
UPDATE workspaces SET name = 'Default' WHERE id = 'ws_default';

CREATE TABLE users (
	id            text PRIMARY KEY,
	email         text NOT NULL UNIQUE, -- stored lowercase
	name          text NOT NULL DEFAULT '',
	password_hash text NOT NULL,        -- bcrypt
	created_at    timestamptz NOT NULL DEFAULT now()
);

-- Tokens are stored as SHA-256 hashes; the plaintext is shown once and never kept.
CREATE TABLE sessions ( -- dashboard
	token_hash   text PRIMARY KEY,
	user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	created_at   timestamptz NOT NULL DEFAULT now(),
	expires_at   timestamptz NOT NULL
);

CREATE TABLE api_tokens ( -- CLI, CI
	id           text PRIMARY KEY,
	user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	name         text NOT NULL,
	token_hash   text NOT NULL UNIQUE,
	created_at   timestamptz NOT NULL DEFAULT now(),
	last_used_at timestamptz
);

CREATE TABLE memberships (
	workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	role         text NOT NULL CHECK (role IN ('owner', 'admin', 'developer', 'viewer')),
	created_at   timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (workspace_id, user_id)
);

CREATE TABLE invitations (
	id           text PRIMARY KEY,
	workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	email        text NOT NULL,
	role         text NOT NULL CHECK (role IN ('owner', 'admin', 'developer', 'viewer')),
	token_hash   text NOT NULL UNIQUE,
	invited_by   text REFERENCES users (id) ON DELETE SET NULL,
	created_at   timestamptz NOT NULL DEFAULT now(),
	expires_at   timestamptz NOT NULL,
	accepted_at  timestamptz
);

CREATE TABLE audit_log (
	id           bigserial PRIMARY KEY,
	workspace_id text REFERENCES workspaces (id) ON DELETE CASCADE,
	actor_id     text REFERENCES users (id) ON DELETE SET NULL,
	actor        text NOT NULL, -- email, or "system"
	via          text NOT NULL, -- cli, dashboard, api, system
	action       text NOT NULL, -- e.g. deploy, variables.set, deployment.approve
	target       text NOT NULL, -- e.g. shop/production/web
	status       int  NOT NULL, -- HTTP status of the request
	details      jsonb NOT NULL DEFAULT '{}',
	ip           text NOT NULL DEFAULT '',
	at           timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_log_workspace_at_idx ON audit_log (workspace_id, at DESC);
