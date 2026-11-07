-- When a workspace's shared archive account was first kept because one of its databases
-- might still use it (on a node that couldn't be reached): it's deleted anyway once
-- PITR_SHARED_KEY_GRACE has passed since.
ALTER TABLE workspace_storage ADD COLUMN shared_key_pending_since timestamptz;
