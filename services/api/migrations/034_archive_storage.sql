-- Point-in-time archives get a storage account per database, limited to the database's
-- own archive (pitr/<service id>/ in its workspace's bucket), and a restore gets a
-- read-only one for its source's archive until it has recovered. The workspace-wide
-- account databases used before is retired once none of them runs with it: its columns
-- are cleared then, and new workspaces never get one. No foreign key to services: a row
-- outlives its database until the account in the store is deleted too.
CREATE TABLE archive_storage (
	service_id    text NOT NULL,
	role          text NOT NULL CHECK (role IN ('archive', 'restore')),
	workspace_id  text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	access_key    text NOT NULL,
	secret_sealed text NOT NULL,
	created_at    timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (service_id, role)
);

ALTER TABLE workspace_storage ALTER COLUMN access_key DROP NOT NULL,
	ALTER COLUMN secret_sealed DROP NOT NULL;
