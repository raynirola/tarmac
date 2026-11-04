-- Phase 5b: per-workspace object storage. The platform signs its own requests as an
-- admin; a workspace's databases (point-in-time archives) get credentials that only
-- reach that workspace's bucket. The secret is encrypted with the workspace's key.
CREATE TABLE workspace_storage (
	workspace_id  text PRIMARY KEY REFERENCES workspaces (id) ON DELETE CASCADE,
	bucket        text NOT NULL UNIQUE,
	access_key    text NOT NULL,
	secret_sealed text NOT NULL,
	created_at    timestamptz NOT NULL DEFAULT now()
);
