-- Phase 4c: GitHub. Installations of the GitHub App connect to workspaces; services link
-- to a repository and branch; pull requests get preview environments; people can sign in
-- with GitHub.

-- Accounts made through GitHub have no password until they set one (password reset).
ALTER TABLE users ALTER COLUMN password_hash DROP NOT NULL;

CREATE TABLE user_identities (
	provider   text NOT NULL,           -- github
	subject    text NOT NULL,           -- the provider's user ID
	user_id    text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	login      text NOT NULL DEFAULT '', -- e.g. the GitHub username
	created_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (provider, subject),
	UNIQUE (provider, user_id)
);

CREATE TABLE github_installations (
	id           bigint PRIMARY KEY, -- GitHub's installation ID
	workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	account      text NOT NULL,      -- the user or organization it's installed on
	account_type text NOT NULL DEFAULT '',
	connected_by text REFERENCES users (id) ON DELETE SET NULL,
	created_at   timestamptz NOT NULL DEFAULT now()
);

-- A service built from a repository: pushes to branch deploy it.
CREATE TABLE service_repos (
	service_id      text PRIMARY KEY REFERENCES services (id) ON DELETE CASCADE,
	installation_id bigint NOT NULL REFERENCES github_installations (id) ON DELETE CASCADE,
	repo            text NOT NULL,          -- owner/name
	repo_id         bigint NOT NULL,
	branch          text NOT NULL,
	root_dir        text NOT NULL DEFAULT '', -- build from this subdirectory (monorepos)
	previews        boolean NOT NULL DEFAULT false, -- pull requests into branch get previews
	created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX service_repos_repo_idx ON service_repos (repo_id, branch);

-- Preview environments made for pull requests.
CREATE TABLE pr_previews (
	environment_id text PRIMARY KEY REFERENCES environments (id) ON DELETE CASCADE,
	base_env_id    text NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
	repo_id        bigint NOT NULL,
	pr             int NOT NULL,
	head_sha       text NOT NULL DEFAULT '',
	UNIQUE (base_env_id, repo_id, pr)
);

-- The one comment per pull request that lists its previews.
CREATE TABLE pr_comments (
	repo_id    bigint NOT NULL,
	pr         int NOT NULL,
	comment_id bigint NOT NULL,
	PRIMARY KEY (repo_id, pr)
);

-- Webhook deliveries already handled (GitHub redelivers; each is acted on once).
CREATE TABLE github_deliveries (
	id          text PRIMARY KEY,
	event       text NOT NULL,
	received_at timestamptz NOT NULL DEFAULT now()
);

-- The commit a deployment was built from, for deployments from GitHub.
ALTER TABLE deployments ADD COLUMN git jsonb;
