-- Accounts a reset or a confirmation link may take back from whoever made them: password
-- signups made unconfirmed once confirmation existed. Older accounts that are still
-- unconfirmed belonged to their owners all along (they may own workspaces with teams),
-- so recovering one only replaces its password and signs it out everywhere.
ALTER TABLE users ADD COLUMN recoverable boolean NOT NULL DEFAULT false;
