-- Phase 3b: engine settings and read replicas for engine-backed services.
ALTER TABLE services
	ADD COLUMN settings      jsonb NOT NULL DEFAULT '{}', -- engine settings the user changed from their defaults
	ADD COLUMN read_replicas int   NOT NULL DEFAULT 0;    -- databases that support it, e.g. Postgres
