-- Phase 5c: nodes. Each environment lives in one cluster (a set of nodes sharing a private
-- network); existing ones stay on the local host. A service whose data lives on one node
-- (a database, an app with volumes) is pinned to it.
ALTER TABLE environments ADD COLUMN cluster text NOT NULL DEFAULT 'local';
ALTER TABLE services ADD COLUMN node_id text;
ALTER TABLE job_runs ADD COLUMN node_id text NOT NULL DEFAULT 'local';
