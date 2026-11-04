-- Environments are named by users; the fixed "kind" goes. Each project has exactly one
-- default environment instead: its apps get the short domains, and commands use it
-- when no environment is named.
ALTER TABLE environments ADD COLUMN is_default boolean NOT NULL DEFAULT false;
UPDATE environments e SET is_default = true WHERE e.id = (
	SELECT x.id FROM environments x WHERE x.project_id = e.project_id
	ORDER BY (x.kind = 'production') DESC, x.created_at LIMIT 1);
ALTER TABLE environments DROP COLUMN kind;
CREATE UNIQUE INDEX environments_one_default ON environments (project_id) WHERE is_default;
