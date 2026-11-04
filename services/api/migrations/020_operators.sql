-- Platform operators (who see and manage the nodes) are a flag on the account, set by
-- whoever runs the platform (`just operator <email>`); no signup grants it. Owners of the
-- built-in workspace were the operators until now, so they keep it.
ALTER TABLE users ADD COLUMN operator boolean NOT NULL DEFAULT false;
UPDATE users SET operator = true
	WHERE id IN (SELECT user_id FROM memberships WHERE workspace_id = 'ws_default' AND role = 'owner');

-- Every account now gets a workspace of its own, so the built-in one goes, unless someone
-- still works in it.
DELETE FROM workspaces w WHERE w.id = 'ws_default'
	AND NOT EXISTS (SELECT 1 FROM projects p WHERE p.workspace_id = w.id)
	AND NOT EXISTS (SELECT 1 FROM memberships m WHERE m.workspace_id = w.id);
