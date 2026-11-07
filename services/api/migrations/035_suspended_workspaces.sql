-- When a suspended workspace's services were last stopped: its apps and workers' and
-- databases' containers stopped and its routes removed (suspend.go). A suspended
-- workspace with none, or one older than its suspension, is stopped by the next sweep.
-- Restoring a workspace clears both.
ALTER TABLE workspaces ADD COLUMN stopped_at timestamptz;
