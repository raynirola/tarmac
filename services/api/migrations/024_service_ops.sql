-- A database's deployments: each start, restart, settings change, upgrade, restore or
-- failover of an engine-backed service, with a log at <data>/logs/<id>.log.
CREATE TABLE service_ops (
	id          text PRIMARY KEY,
	service_id  text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	kind        text NOT NULL, -- create, restart, settings, upgrade, restore, failover, resume
	reason      text NOT NULL DEFAULT '',
	status      text NOT NULL, -- running, succeeded, failed
	error       text NOT NULL DEFAULT '',
	started_at  timestamptz NOT NULL DEFAULT now(),
	finished_at timestamptz
);
CREATE INDEX service_ops_service_started_idx ON service_ops (service_id, started_at DESC);
CREATE TRIGGER service_ops_changes AFTER INSERT OR UPDATE ON service_ops FOR EACH ROW EXECUTE FUNCTION tarmac_notify_change();
