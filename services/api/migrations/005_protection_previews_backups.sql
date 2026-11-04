-- Phase 3a: protected environments, preview environments, promotion and backups.

ALTER TABLE environments
	ADD COLUMN protected  boolean NOT NULL DEFAULT false, -- deployments wait for approval
	ADD COLUMN expires_at timestamptz;                    -- preview environments are deleted after this

ALTER TABLE deployments
	ADD COLUMN plan          jsonb,                      -- what an awaiting deployment runs once approved
	ADD COLUMN source_key    text NOT NULL DEFAULT '',   -- uploaded source archive, for rebuilds and promotion
	ADD COLUMN promoted_from text NOT NULL DEFAULT '',   -- deployment whose source this rebuilt elsewhere
	ADD COLUMN approved_at   timestamptz;

ALTER TABLE services
	ADD COLUMN backup_schedule  text NOT NULL DEFAULT '', -- cron (UTC), engine-backed services
	ADD COLUMN backup_retention int  NOT NULL DEFAULT 7;  -- scheduled backups kept

CREATE TABLE backups (
	id          text PRIMARY KEY,
	service_id  text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	trigger     text NOT NULL,                -- manual, schedule
	status      text NOT NULL,                -- running, completed, failed
	object_key  text NOT NULL DEFAULT '',     -- in the tarmac-backups bucket
	size_bytes  bigint NOT NULL DEFAULT 0,
	error       text NOT NULL DEFAULT '',
	started_at  timestamptz NOT NULL DEFAULT now(),
	finished_at timestamptz
);
CREATE INDEX backups_service_started_idx ON backups (service_id, started_at DESC);
