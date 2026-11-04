-- Realtime updates: every change to the state of a deployment, service, job run or
-- backup is announced on the tarmac_changes channel, whatever code made it. API instances
-- LISTEN and stream the new state to WebSocket subscribers (realtime.go). The
-- notification carries only what changed; listeners load the rest.
CREATE FUNCTION tarmac_notify_change() RETURNS trigger AS $$
BEGIN
	IF TG_OP = 'INSERT' OR NEW.status IS DISTINCT FROM OLD.status OR NEW.error IS DISTINCT FROM OLD.error THEN
		PERFORM pg_notify('tarmac_changes', json_build_object('table', TG_TABLE_NAME, 'id', NEW.id)::text);
	END IF;
	RETURN NEW;
END
$$ LANGUAGE plpgsql;

CREATE TRIGGER deployments_changes AFTER INSERT OR UPDATE ON deployments FOR EACH ROW EXECUTE FUNCTION tarmac_notify_change();
CREATE TRIGGER services_changes AFTER INSERT OR UPDATE ON services FOR EACH ROW EXECUTE FUNCTION tarmac_notify_change();
CREATE TRIGGER job_runs_changes AFTER INSERT OR UPDATE ON job_runs FOR EACH ROW EXECUTE FUNCTION tarmac_notify_change();
CREATE TRIGGER backups_changes AFTER INSERT OR UPDATE ON backups FOR EACH ROW EXECUTE FUNCTION tarmac_notify_change();
