-- Workspace → project → environment → service → deployment.
-- Replaces the v0 prototype tables (one flat "project" per app); their data isn't migrated.
DROP TABLE IF EXISTS attachments, env_vars, databases, deployments, projects CASCADE;

CREATE TABLE workspaces (
	id         text PRIMARY KEY,
	slug       text NOT NULL UNIQUE,
	created_at timestamptz NOT NULL DEFAULT now()
);
-- Until auth and members exist (roadmap phase 4), everything lives in one workspace.
INSERT INTO workspaces (id, slug) VALUES ('ws_default', 'default');

CREATE TABLE projects (
	id           text PRIMARY KEY,
	workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	slug         text NOT NULL,
	created_at   timestamptz NOT NULL DEFAULT now(),
	UNIQUE (workspace_id, slug)
);

CREATE TABLE environments (
	id         text PRIMARY KEY,
	project_id text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
	slug       text NOT NULL,
	kind       text NOT NULL, -- production, staging, development, preview
	created_at timestamptz NOT NULL DEFAULT now(),
	UNIQUE (project_id, slug)
);

CREATE TABLE services (
	id             text PRIMARY KEY,
	environment_id text NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
	slug           text NOT NULL,
	type           text NOT NULL,             -- app, worker, or an engine category (database, cache, ...)
	engine         text NOT NULL DEFAULT '',  -- set for engine-backed services
	version        text NOT NULL DEFAULT '',
	domain         text UNIQUE,               -- generated hostname label, apps only
	start_command  text NOT NULL DEFAULT '',
	pre_deploy     text NOT NULL DEFAULT '',
	-- Runtime state of engine-backed services; apps and workers keep theirs on deployments.
	status         text NOT NULL DEFAULT '',
	credentials    jsonb NOT NULL DEFAULT '{}',
	container      text NOT NULL DEFAULT '',
	host_port      int  NOT NULL DEFAULT 0,
	error          text NOT NULL DEFAULT '',
	created_at     timestamptz NOT NULL DEFAULT now(),
	UNIQUE (environment_id, slug)
);

-- A link injects an engine-backed service's connection variables into another service.
CREATE TABLE service_links (
	service_id text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	target_id  text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	env_prefix text NOT NULL DEFAULT '',
	created_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (service_id, target_id)
);

-- Exactly one scope column is set. TODO: encrypt values at rest (roadmap phase 5).
CREATE TABLE variables (
	project_id     text REFERENCES projects (id) ON DELETE CASCADE,
	environment_id text REFERENCES environments (id) ON DELETE CASCADE,
	service_id     text REFERENCES services (id) ON DELETE CASCADE,
	key            text NOT NULL,
	value          text NOT NULL,
	CHECK (num_nonnulls(project_id, environment_id, service_id) = 1),
	UNIQUE NULLS NOT DISTINCT (project_id, environment_id, service_id, key)
);

CREATE TABLE deployments (
	id          text PRIMARY KEY,
	service_id  text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	status      text NOT NULL,
	trigger     text NOT NULL,             -- upload, redeploy, rollback, config
	reason      text NOT NULL DEFAULT '',
	rollback_of text NOT NULL DEFAULT '',  -- deployment whose image and config this restores
	image       text NOT NULL DEFAULT '',
	config      jsonb NOT NULL DEFAULT '{}', -- snapshot: variables, start command, pre-deploy
	container   text NOT NULL DEFAULT '',
	host_port   int  NOT NULL DEFAULT 0,
	error       text NOT NULL DEFAULT '',
	created_at  timestamptz NOT NULL DEFAULT now(),
	updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX deployments_service_created_idx ON deployments (service_id, created_at DESC);
