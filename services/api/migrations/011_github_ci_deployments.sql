-- Phase 4c follow-ups: deploy only once CI passes, and commits waiting for it.

ALTER TABLE service_repos ADD COLUMN wait_for_ci boolean NOT NULL DEFAULT false;

-- The latest commit per service that's waiting for its checks; a newer push replaces it.
CREATE TABLE pending_commits (
	service_id text PRIMARY KEY REFERENCES services (id) ON DELETE CASCADE,
	git        jsonb NOT NULL, -- the GitCommit to deploy
	reason     text NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now()
);
