-- Phase 5a: encryption at rest, and point-in-time restore for Postgres.

-- Each workspace's data key, wrapped (AES-256-GCM) by a platform master key. Secrets in
-- this database and objects in storage are encrypted with it. Deleting a workspace
-- deletes its key, so copies of its data elsewhere (backups of this database, objects)
-- can't be decrypted any more.
CREATE TABLE workspace_keys (
	workspace_id  text PRIMARY KEY REFERENCES workspaces (id) ON DELETE CASCADE,
	master_key_id text NOT NULL,
	wrapped_key   bytea NOT NULL,
	created_at    timestamptz NOT NULL DEFAULT now(),
	rewrapped_at  timestamptz
);

-- Point-in-time restore: continuous WAL archiving for a Postgres service.
ALTER TABLE services
	ADD COLUMN pitr boolean NOT NULL DEFAULT false,
	ADD COLUMN pitr_since timestamptz,       -- when archiving started; the earliest restorable point once a base backup finished
	ADD COLUMN pitr_base_backup_at timestamptz; -- the latest base backup
