-- Phase 4b: password resets, emailed invitations, and notification channels.

CREATE TABLE password_resets (
	token_hash text PRIMARY KEY,
	user_id    text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL,
	used_at    timestamptz
);
CREATE INDEX password_resets_user_idx ON password_resets (user_id, created_at DESC);

-- Where a workspace's events go: a generic webhook (signed JSON) or a Slack incoming webhook.
CREATE TABLE notification_channels (
	id           text PRIMARY KEY,
	workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	name         text NOT NULL,
	kind         text NOT NULL CHECK (kind IN ('webhook', 'slack')),
	url          text NOT NULL,
	secret       text NOT NULL DEFAULT '', -- signs webhook bodies; shown once
	events       text[] NOT NULL DEFAULT '{}', -- empty means every event
	project_id   text REFERENCES projects (id) ON DELETE CASCADE, -- NULL means every project
	created_at   timestamptz NOT NULL DEFAULT now(),
	UNIQUE (workspace_id, name)
);

CREATE TABLE notification_deliveries (
	id         bigserial PRIMARY KEY,
	channel_id text NOT NULL REFERENCES notification_channels (id) ON DELETE CASCADE,
	event      text NOT NULL,
	summary    text NOT NULL,
	status     int NOT NULL DEFAULT 0, -- HTTP status of the last attempt; 0 if it never connected
	error      text NOT NULL DEFAULT '',
	attempts   int NOT NULL DEFAULT 0,
	at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX notification_deliveries_channel_idx ON notification_deliveries (channel_id, at DESC);
