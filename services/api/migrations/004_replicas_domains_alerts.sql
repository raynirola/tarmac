-- Phase 2b: replicas, custom domains and alerts.
-- (Network logs and metrics live in ClickHouse; see clickhouse.go.)

ALTER TABLE services ADD COLUMN replicas int NOT NULL DEFAULT 1; -- apps and workers

-- One entry per replica: [{"container": "...", "host_port": 20001}]. The container and
-- host_port columns keep the first replica's, for single-instance callers.
ALTER TABLE deployments ADD COLUMN instances jsonb NOT NULL DEFAULT '[]';
UPDATE deployments SET instances = jsonb_build_array(jsonb_build_object('container', container, 'host_port', host_port))
WHERE container <> '';

-- Custom hostnames for apps, on top of their generated domain.
CREATE TABLE domains (
	hostname   text PRIMARY KEY,
	service_id text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE alert_rules (
	id             text PRIMARY KEY,
	service_id     text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	metric         text NOT NULL,             -- cpu, memory, error_rate, latency_p95
	threshold      double precision NOT NULL, -- fires when the metric is above it
	window_minutes int  NOT NULL,             -- averaged over this window
	webhook_url    text NOT NULL DEFAULT '',  -- POSTed to when the state changes
	state          text NOT NULL DEFAULT 'ok', -- ok, firing
	last_value     double precision,
	changed_at     timestamptz NOT NULL DEFAULT now(),
	created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE alert_events (
	id      bigserial PRIMARY KEY,
	rule_id text NOT NULL REFERENCES alert_rules (id) ON DELETE CASCADE,
	state   text NOT NULL,
	value   double precision,
	at      timestamptz NOT NULL DEFAULT now()
);
