-- Phase 2a: scheduled jobs, volumes and healthcheck paths.
ALTER TABLE services
	ADD COLUMN schedule         text NOT NULL DEFAULT '', -- cron expression (UTC), scheduled jobs only
	ADD COLUMN healthcheck_path text NOT NULL DEFAULT ''; -- apps; '' accepts any HTTP response on /

-- One execution of a scheduled job, using its live deployment's image and config.
CREATE TABLE job_runs (
	id            text PRIMARY KEY,
	service_id    text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	deployment_id text NOT NULL REFERENCES deployments (id) ON DELETE CASCADE,
	trigger       text NOT NULL, -- schedule, manual
	status        text NOT NULL, -- running, succeeded, failed
	exit_code     int,
	error         text NOT NULL DEFAULT '',
	started_at    timestamptz NOT NULL DEFAULT now(),
	finished_at   timestamptz
);
CREATE INDEX job_runs_service_started_idx ON job_runs (service_id, started_at DESC);

-- Persistent directories for apps, workers and jobs; each is a Docker volume named tarmac-<id>.
CREATE TABLE volumes (
	id         text PRIMARY KEY,
	service_id text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	mount_path text NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	UNIQUE (service_id, mount_path)
);
