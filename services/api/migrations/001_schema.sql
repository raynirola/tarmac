-- The platform's schema. Later changes are new migrations after this one (migrate.go).

-- --- Workspaces, projects, environments, services

-- A workspace holds projects and has members. A suspended one (its creator's address
-- was recovered by its owner, and nobody else was a member) is seen by nobody; its
-- services are stopped (stopped_at) until an operator restores or deletes it.
CREATE TABLE workspaces (
	id           text PRIMARY KEY,
	slug         text NOT NULL UNIQUE,
	name         text NOT NULL DEFAULT '',
	created_at   timestamptz NOT NULL DEFAULT now(),
	suspended_at timestamptz,
	stopped_at   timestamptz -- when a suspended workspace's services were last stopped (suspend.go)
);

CREATE TABLE projects (
	id           text PRIMARY KEY,
	workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	slug         text NOT NULL,
	created_at   timestamptz NOT NULL DEFAULT now(),
	UNIQUE (workspace_id, slug)
);

-- Environments are named by users. Each project has exactly one default environment: its
-- apps get the short domains, and commands use it when no environment is named. Each
-- environment lives in one cluster (a set of nodes sharing a private network).
CREATE TABLE environments (
	id         text PRIMARY KEY,
	project_id text NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
	slug       text NOT NULL,
	is_default boolean NOT NULL DEFAULT false,
	protected  boolean NOT NULL DEFAULT false, -- deployments wait for approval
	expires_at timestamptz,                    -- preview environments are deleted after this
	cluster    text NOT NULL DEFAULT 'local',
	created_at timestamptz NOT NULL DEFAULT now(),
	UNIQUE (project_id, slug)
);
CREATE UNIQUE INDEX environments_one_default ON environments (project_id) WHERE is_default;

-- Apps, workers, scheduled jobs and engine-backed services (databases, caches, queues,
-- buckets). Engine-backed services keep their runtime state here; apps and workers keep
-- theirs on deployments. A service whose data lives on one node (a database, an app with
-- volumes) is pinned to it (node_id).
CREATE TABLE services (
	id               text PRIMARY KEY,
	environment_id   text NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
	slug             text NOT NULL,
	type             text NOT NULL,            -- app, worker, cron, or an engine category (database, cache, ...)
	engine           text NOT NULL DEFAULT '', -- set for engine-backed services
	version          text NOT NULL DEFAULT '',
	domain           text UNIQUE,              -- generated hostname label, apps only
	start_command    text NOT NULL DEFAULT '',
	pre_deploy       text NOT NULL DEFAULT '',
	schedule         text NOT NULL DEFAULT '', -- cron expression (UTC), scheduled jobs only
	healthcheck_path text NOT NULL DEFAULT '', -- apps; '' accepts any HTTP response on /
	port             integer NOT NULL DEFAULT 0, -- the port an app listens on (0: $PORT, 8080)
	replicas         integer NOT NULL DEFAULT 1, -- apps and workers
	-- Autoscaling bounds and targets, and scale-to-zero: an app with sleep_after_s > 0 is
	-- stopped after that long without requests, and woken by the next one.
	min_replicas     integer NOT NULL DEFAULT 0,
	max_replicas     integer NOT NULL DEFAULT 0,
	target_cpu       integer NOT NULL DEFAULT 0,
	target_rps       integer NOT NULL DEFAULT 0,
	sleep_after_s    integer NOT NULL DEFAULT 0,
	sleeping         boolean NOT NULL DEFAULT false,
	-- Resource limits: CPU in cores, memory in MB; NULL means the service type's default.
	cpu_limit        real,
	memory_limit_mb  integer,
	node_id          text,
	-- Engine-backed services.
	status           text NOT NULL DEFAULT '',
	error            text NOT NULL DEFAULT '',
	credentials      jsonb NOT NULL DEFAULT '{}', -- sealed (crypto.go)
	container        text NOT NULL DEFAULT '',
	host_port        integer NOT NULL DEFAULT 0,
	settings         jsonb NOT NULL DEFAULT '{}', -- engine settings changed from their defaults
	read_replicas    integer NOT NULL DEFAULT 0,
	failover         boolean NOT NULL DEFAULT false, -- fail over to a read replica automatically
	data_volume      text,    -- NULL means tarmac-<id>-data; an upgrade or a failover moves it
	backup_schedule  text NOT NULL DEFAULT '', -- cron (UTC)
	backup_retention integer NOT NULL DEFAULT 7, -- scheduled backups kept
	-- Point-in-time restore: continuous WAL archiving. pitr_since is when archiving
	-- started, the earliest restorable point once a base backup finished.
	pitr                boolean NOT NULL DEFAULT false,
	pitr_since          timestamptz,
	pitr_base_backup_at timestamptz,
	-- A database being restored to a point in time can't be resumed if interrupted (its
	-- restore settings are in memory), so it's marked and fails clearly.
	restoring        boolean NOT NULL DEFAULT false,
	-- A database cloned with its data (branch.go) copies it from this service before it's
	-- first reported ready; cleared once copied, so a restart mid-provisioning still does.
	branch_from      text,
	created_at       timestamptz NOT NULL DEFAULT now(),
	UNIQUE (environment_id, slug)
);

-- Variables, each in exactly one scope: shared by a project, an environment's, or a
-- service's own. Values are sealed (crypto.go). A secret's value is hidden once set,
-- though services get it like any other.
CREATE TABLE variables (
	project_id     text REFERENCES projects (id) ON DELETE CASCADE,
	environment_id text REFERENCES environments (id) ON DELETE CASCADE,
	service_id     text REFERENCES services (id) ON DELETE CASCADE,
	key            text NOT NULL,
	value          text NOT NULL,
	secret         boolean NOT NULL DEFAULT false,
	CHECK (num_nonnulls(project_id, environment_id, service_id) = 1),
	UNIQUE NULLS NOT DISTINCT (project_id, environment_id, service_id, key)
);

-- Persistent directories for apps, workers and jobs. The size limit (MB) is soft: usage
-- is measured and warned about as it fills; writes aren't stopped.
CREATE TABLE volumes (
	id         text PRIMARY KEY,
	service_id text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	name       text NOT NULL,
	mount_path text NOT NULL,
	size_mb    integer NOT NULL DEFAULT 5120,
	created_at timestamptz NOT NULL DEFAULT now(),
	UNIQUE (service_id, mount_path)
);
CREATE UNIQUE INDEX volumes_service_name_idx ON volumes (service_id, name);

-- Custom hostnames for apps, on top of their generated domain. A new one is pending until
-- a DNS TXT record _tarmac-challenge.<hostname> holds its verification token (*.localhost
-- names, for local development, are verified when added); only verified ones are routed.
-- Several apps can claim a hostname while it's pending, so a squatter can't block its
-- owner: the first to verify it gets it, and the other claims are dropped.
CREATE TABLE domains (
	hostname           text NOT NULL,
	service_id         text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	verification_token text NOT NULL,
	verified_at        timestamptz,
	created_at         timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (hostname, service_id)
);
CREATE UNIQUE INDEX domains_verified_key ON domains (hostname) WHERE verified_at IS NOT NULL;

-- --- Deployments, operations, runs, backups

CREATE TABLE deployments (
	id              text PRIMARY KEY,
	service_id      text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	status          text NOT NULL,
	trigger         text NOT NULL,
	reason          text NOT NULL DEFAULT '',
	error           text NOT NULL DEFAULT '',
	rollback_of     text NOT NULL DEFAULT '', -- deployment whose image and config this restores
	promoted_from   text NOT NULL DEFAULT '', -- deployment whose source this rebuilt elsewhere
	image           text NOT NULL DEFAULT '',
	image_pruned_at timestamptz,              -- its image was cleaned up: it can't be rolled back to
	runtime         text NOT NULL DEFAULT '', -- what its build runs (node, laravel, docker...), for the icon
	source_key      text NOT NULL DEFAULT '', -- its source archive, for rebuilds and promotion
	git             jsonb,                    -- the commit it was built from, if from GitHub
	config          jsonb,                    -- sealed snapshot: variables, start command, pre-deploy
	plan            jsonb,                    -- sealed: what it runs once approved, or resumes
	approved_at     timestamptz,
	-- Its containers, one per replica: [{"container": "...", "host_port": 20001}];
	-- container and host_port are the first replica's.
	instances       jsonb NOT NULL DEFAULT '[]',
	container       text NOT NULL DEFAULT '',
	host_port       integer NOT NULL DEFAULT 0,
	created_at      timestamptz NOT NULL DEFAULT now(),
	updated_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX deployments_service_created_idx ON deployments (service_id, created_at DESC);

-- A database's deployments: each start, restart, settings change, upgrade, restore or
-- failover of an engine-backed service, with a log of its own (logfiles.go).
CREATE TABLE service_ops (
	id          text PRIMARY KEY,
	service_id  text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	kind        text NOT NULL, -- create, restart, settings, upgrade, restore, failover, resume
	reason      text NOT NULL DEFAULT '',
	status      text NOT NULL, -- running, succeeded, failed
	error       text NOT NULL DEFAULT '',
	started_at  timestamptz NOT NULL DEFAULT now(),
	finished_at timestamptz
);
CREATE INDEX service_ops_service_started_idx ON service_ops (service_id, started_at DESC);

-- One execution of a scheduled job, using its live deployment's image and config.
CREATE TABLE job_runs (
	id            text PRIMARY KEY,
	service_id    text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	deployment_id text NOT NULL REFERENCES deployments (id) ON DELETE CASCADE,
	trigger       text NOT NULL, -- schedule, manual
	status        text NOT NULL, -- running, succeeded, failed
	exit_code     integer,
	error         text NOT NULL DEFAULT '',
	node_id       text NOT NULL DEFAULT 'local',
	started_at    timestamptz NOT NULL DEFAULT now(),
	finished_at   timestamptz
);
CREATE INDEX job_runs_service_started_idx ON job_runs (service_id, started_at DESC);

CREATE TABLE backups (
	id          text PRIMARY KEY,
	service_id  text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	trigger     text NOT NULL,            -- manual, schedule
	status      text NOT NULL,            -- running, completed, failed
	object_key  text NOT NULL DEFAULT '', -- in the tarmac-backups bucket
	size_bytes  bigint NOT NULL DEFAULT 0,
	error       text NOT NULL DEFAULT '',
	started_at  timestamptz NOT NULL DEFAULT now(),
	finished_at timestamptz
);
CREATE INDEX backups_service_started_idx ON backups (service_id, started_at DESC);

-- Every change to the state of a deployment, operation, service, job run or backup is
-- announced on the tarmac_changes channel, whatever code made it. API instances LISTEN
-- and stream the new state to subscribers (realtime.go). The notification carries only
-- what changed; listeners load the rest.
CREATE FUNCTION tarmac_notify_change() RETURNS trigger AS $$
BEGIN
	IF TG_OP = 'INSERT' OR NEW.status IS DISTINCT FROM OLD.status OR NEW.error IS DISTINCT FROM OLD.error THEN
		PERFORM pg_notify('tarmac_changes', json_build_object('table', TG_TABLE_NAME, 'id', NEW.id)::text);
	END IF;
	RETURN NEW;
END
$$ LANGUAGE plpgsql;

CREATE TRIGGER deployments_changes AFTER INSERT OR UPDATE ON deployments FOR EACH ROW EXECUTE FUNCTION tarmac_notify_change();
CREATE TRIGGER service_ops_changes AFTER INSERT OR UPDATE ON service_ops FOR EACH ROW EXECUTE FUNCTION tarmac_notify_change();
CREATE TRIGGER services_changes AFTER INSERT OR UPDATE ON services FOR EACH ROW EXECUTE FUNCTION tarmac_notify_change();
CREATE TRIGGER job_runs_changes AFTER INSERT OR UPDATE ON job_runs FOR EACH ROW EXECUTE FUNCTION tarmac_notify_change();
CREATE TRIGGER backups_changes AFTER INSERT OR UPDATE ON backups FOR EACH ROW EXECUTE FUNCTION tarmac_notify_change();

-- --- Alerts

CREATE TABLE alert_rules (
	id             text PRIMARY KEY,
	service_id     text NOT NULL REFERENCES services (id) ON DELETE CASCADE,
	metric         text NOT NULL,              -- cpu, memory, error_rate, latency_p95
	threshold      double precision NOT NULL,  -- fires when the metric is above it
	window_minutes integer NOT NULL,           -- averaged over this window
	webhook_url    text NOT NULL DEFAULT '',   -- sealed; POSTed to when the state changes
	state          text NOT NULL DEFAULT 'ok', -- ok, firing
	last_value     double precision,
	changed_at     timestamptz NOT NULL DEFAULT now(),
	created_at     timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE alert_events (
	id      bigserial PRIMARY KEY,
	rule_id text NOT NULL REFERENCES alert_rules (id) ON DELETE CASCADE,
	state   text NOT NULL,
	value   double precision,
	at      timestamptz NOT NULL DEFAULT now()
);

-- --- Accounts

-- Every address is stored with its mailbox (mailbox.go), the inbox it reaches, which the
-- limits on email and sign-ups count by. An account's credentials epoch moves on whenever
-- it's signed out everywhere; credentials are only made for the epoch read when the
-- request was authenticated (credentials.go). Operators see and manage the nodes.
-- recoverable marks an unconfirmed password sign-up, which a reset or confirmation link
-- may take back from whoever made it. second_factor_failures counts wrong second-factor
-- codes in a row, from every sign-in, and second_factor_locked_until refuses codes for a
-- while after many (second_factor_lockout.go); a right code clears both.
CREATE TABLE users (
	id                 text PRIMARY KEY,
	email              text NOT NULL UNIQUE, -- stored lowercase
	mailbox            text NOT NULL,
	name               text NOT NULL DEFAULT '',
	password_hash      text,                 -- bcrypt; none for an account made through GitHub
	email_verified     boolean NOT NULL DEFAULT false,
	operator           boolean NOT NULL DEFAULT false,
	creates_workspaces boolean NOT NULL DEFAULT false, -- may create workspaces when sign-ups are by invitation only
	recoverable        boolean NOT NULL DEFAULT false,
	credentials_epoch  bigint NOT NULL DEFAULT 0,
	second_factor_failures     integer NOT NULL DEFAULT 0,
	second_factor_locked_until timestamptz,
	created_at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX users_mailbox_idx ON users (mailbox, created_at DESC);

-- Secrets in sessions, tokens and links are stored as SHA-256 hashes; the plaintext is
-- shown once and never kept. verified_at is when the credential's user last proved both
-- factors; changing factors, the password or making tokens takes a recent one.
CREATE TABLE sessions ( -- dashboard
	token_hash  text PRIMARY KEY,
	user_id     text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	created_at  timestamptz NOT NULL DEFAULT now(),
	expires_at  timestamptz NOT NULL,
	verified_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE api_tokens ( -- CLI, CI
	id           text PRIMARY KEY,
	user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	name         text NOT NULL,
	token_hash   text NOT NULL UNIQUE,
	scope        text NOT NULL DEFAULT 'full' CHECK (scope IN ('full', 'read')), -- read: a viewer's reads, no changes
	expires_at   timestamptz NOT NULL,
	verified_at  timestamptz, -- none for tokens made by other tokens; a CLI sign-in approved in the browser has its approver's
	created_at   timestamptz NOT NULL DEFAULT now(),
	last_used_at timestamptz
);

-- Sign-ins waiting for their second factor (or for a first one to be enrolled): a
-- dashboard browser's (kind session, its cookie's hash bound to the host like a
-- session's) or an API challenge's (kind api). email_proved says its account proved it
-- has its address (a code emailed to it, or a link from it) in this sign-in, which
-- enrolling a first factor takes; enrolled says a factor was just enrolled in it, so it
-- only waits for its recovery codes to be seen.
CREATE TABLE pending_sign_ins (
	token_hash   text PRIMARY KEY,
	user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	kind         text NOT NULL,
	first_factor text NOT NULL, -- password or github
	next         text NOT NULL DEFAULT '/',
	email_proved boolean NOT NULL DEFAULT false,
	enrolled     boolean NOT NULL DEFAULT false,
	failures     integer NOT NULL DEFAULT 0,
	created_at   timestamptz NOT NULL DEFAULT now(),
	expires_at   timestamptz NOT NULL
);
CREATE INDEX pending_sign_ins_user ON pending_sign_ins (user_id);
CREATE INDEX pending_sign_ins_expires ON pending_sign_ins (expires_at);

-- Codes emailed to an account's confirmed address before it enrolls its first second
-- factor (email_codes.go), as SHA-256 hashes. Each is for one pending sign-in
-- (pending_hash), works once, until it expires, and allows a few wrong tries. Rows
-- outlive their sign-in, so the limit on how many go to a mailbox counts them; they're
-- reaped after a day.
CREATE TABLE email_codes (
	id           text PRIMARY KEY,
	pending_hash text NOT NULL,
	user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	mailbox      text NOT NULL,
	code_hash    text NOT NULL,
	failures     integer NOT NULL DEFAULT 0,
	created_at   timestamptz NOT NULL DEFAULT now(),
	expires_at   timestamptz NOT NULL,
	used_at      timestamptz
);
CREATE INDEX email_codes_pending ON email_codes (pending_hash, created_at DESC);
CREATE INDEX email_codes_mailbox ON email_codes (mailbox, created_at DESC);

-- CLI sign-ins waiting for approval in the browser (cli_approval.go): the poll handle's
-- hash, the short code to type, who asked (their client and network as the limits count
-- them, their address and user agent, to show whoever approves), and, once approved,
-- the account, its credentials epoch and when it last proved both factors.
CREATE TABLE cli_approvals (
	handle_hash  text PRIMARY KEY,
	code         text NOT NULL UNIQUE,
	client       text NOT NULL,
	network      text NOT NULL,
	ip           text NOT NULL,
	user_agent   text NOT NULL DEFAULT '',
	created_at   timestamptz NOT NULL DEFAULT now(),
	expires_at   timestamptz NOT NULL,
	next_poll_at timestamptz NOT NULL DEFAULT now(),
	approved_by  text REFERENCES users (id) ON DELETE CASCADE,
	approved_epoch       bigint,
	approved_verified_at timestamptz
);
CREATE INDEX cli_approvals_client ON cli_approvals (client, expires_at);
CREATE INDEX cli_approvals_network ON cli_approvals (network, expires_at);

-- Passkey ceremonies between their two requests (passkeys.go): the ID's hash, what it's
-- for, whose it is (a registration's account, or ''), the relying party, WebAuthn's
-- session data, and the client that began it, which a limit counts by.
CREATE TABLE passkey_ceremonies (
	id_hash    text PRIMARY KEY,
	purpose    text NOT NULL,
	user_id    text NOT NULL DEFAULT '',
	rp_id      text NOT NULL,
	data       jsonb NOT NULL,
	client     text NOT NULL,
	expires_at timestamptz NOT NULL
);
CREATE INDEX passkey_ceremonies_client ON passkey_ceremonies (client, expires_at);

-- Authenticator apps. One counts once its first code is entered (confirmed_at);
-- last_step is the latest 30-second step a code was used for, so none is used twice.
CREATE TABLE totp_devices (
	id           text PRIMARY KEY,
	user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	name         text NOT NULL,
	secret       text NOT NULL, -- sealed (kind totp-secret)
	last_step    bigint NOT NULL DEFAULT 0,
	confirmed_at timestamptz,
	created_at   timestamptz NOT NULL DEFAULT now(),
	last_used_at timestamptz
);
CREATE INDEX totp_devices_user ON totp_devices (user_id);

-- Passkeys (WebAuthn credentials), each for the host (relying party) it was made on.
CREATE TABLE passkeys (
	id               text PRIMARY KEY,
	user_id          text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	name             text NOT NULL,
	rp_id            text NOT NULL,
	credential_id    bytea NOT NULL UNIQUE,
	public_key       bytea NOT NULL,
	sign_count       bigint NOT NULL DEFAULT 0,
	transports       text[] NOT NULL DEFAULT '{}',
	aaguid           bytea,
	backup_eligible  boolean NOT NULL DEFAULT false,
	backup_state     boolean NOT NULL DEFAULT false,
	attestation_type text NOT NULL DEFAULT '',
	created_at       timestamptz NOT NULL DEFAULT now(),
	last_used_at     timestamptz
);
CREATE INDEX passkeys_user ON passkeys (user_id);

-- Single-use recovery codes, as SHA-256 hashes.
CREATE TABLE recovery_codes (
	user_id    text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	code_hash  text NOT NULL,
	used_at    timestamptz,
	created_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (user_id, code_hash)
);

CREATE TABLE password_resets (
	token_hash text PRIMARY KEY,
	user_id    text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL,
	used_at    timestamptz
);
CREATE INDEX password_resets_user_idx ON password_resets (user_id, created_at DESC);

-- Confirmation links (tmv_...). Each works once, until it expires, and only while the
-- account still has the address it was sent to.
CREATE TABLE email_verifications (
	token_hash text PRIMARY KEY,
	user_id    text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	email      text NOT NULL,
	mailbox    text NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now(),
	expires_at timestamptz NOT NULL,
	used_at    timestamptz
);
CREATE INDEX email_verifications_user_idx ON email_verifications (user_id, created_at DESC);
CREATE INDEX email_verifications_mailbox_idx ON email_verifications (mailbox, created_at DESC);

-- Sign-in links to other providers (GitHub). A password reset or recovery marks every
-- link of the account unconfirmed: whoever had the account may have linked their own as
-- a way back in (github_identities.go).
CREATE TABLE user_identities (
	provider   text NOT NULL,            -- github
	subject    text NOT NULL,            -- the provider's user ID
	user_id    text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	login      text NOT NULL DEFAULT '', -- e.g. the GitHub username
	confirmed  boolean NOT NULL DEFAULT true,
	created_at timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (provider, subject),
	UNIQUE (provider, user_id)
);

-- --- Members, invitations, audit

CREATE TABLE memberships (
	workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	user_id      text NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	role         text NOT NULL CHECK (role IN ('owner', 'admin', 'developer', 'viewer')),
	created_at   timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (workspace_id, user_id)
);

CREATE TABLE invitations (
	id           text PRIMARY KEY,
	workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	email        text NOT NULL,
	mailbox      text NOT NULL,
	role         text NOT NULL CHECK (role IN ('owner', 'admin', 'developer', 'viewer')),
	token_hash   text NOT NULL UNIQUE,
	invited_by   text REFERENCES users (id) ON DELETE SET NULL,
	created_at   timestamptz NOT NULL DEFAULT now(),
	expires_at   timestamptz NOT NULL,
	accepted_at  timestamptz
);
CREATE INDEX invitations_mailbox_idx ON invitations (mailbox, created_at DESC);

CREATE TABLE audit_log (
	id           bigserial PRIMARY KEY,
	workspace_id text REFERENCES workspaces (id) ON DELETE CASCADE,
	actor_id     text REFERENCES users (id) ON DELETE SET NULL,
	actor        text NOT NULL, -- email, or "system"
	via          text NOT NULL, -- cli, dashboard, api, system
	action       text NOT NULL, -- e.g. deploy, variables.set, deployment.approve
	target       text NOT NULL, -- e.g. shop/production/web
	status       integer NOT NULL, -- HTTP status of the request
	details      jsonb NOT NULL DEFAULT '{}',
	ip           text NOT NULL DEFAULT '',
	at           timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_log_workspace_at_idx ON audit_log (workspace_id, at DESC);

-- --- Notifications

-- Where a workspace's events go: a generic webhook (signed JSON) or a Slack incoming
-- webhook. url and secret are sealed.
CREATE TABLE notification_channels (
	id           text PRIMARY KEY,
	workspace_id text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	name         text NOT NULL,
	kind         text NOT NULL CHECK (kind IN ('webhook', 'slack')),
	url          text NOT NULL,
	secret       text NOT NULL DEFAULT '', -- signs webhook bodies; shown once
	events       text[] NOT NULL DEFAULT '{}', -- empty means every event
	project_id   text REFERENCES projects (id) ON DELETE CASCADE, -- NULL means every project
	created_at   timestamptz NOT NULL DEFAULT now(),
	UNIQUE (workspace_id, name)
);

CREATE TABLE notification_deliveries (
	id         bigserial PRIMARY KEY,
	channel_id text NOT NULL REFERENCES notification_channels (id) ON DELETE CASCADE,
	event      text NOT NULL,
	summary    text NOT NULL,
	status     integer NOT NULL DEFAULT 0, -- HTTP status of the last attempt; 0 if it never connected
	error      text NOT NULL DEFAULT '',
	attempts   integer NOT NULL DEFAULT 0,
	at         timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX notification_deliveries_channel_idx ON notification_deliveries (channel_id, at DESC);

-- --- GitHub

-- Installations of the GitHub App, each connected to a workspace once an admin of its
-- GitHub account confirmed it.
CREATE TABLE github_installations (
	id                 bigint PRIMARY KEY, -- GitHub's installation ID
	workspace_id       text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	account            text NOT NULL,      -- the user or organization it's installed on
	account_type       text NOT NULL DEFAULT '',
	connected_by       text REFERENCES users (id) ON DELETE SET NULL,
	confirmed_by_admin boolean NOT NULL,
	created_at         timestamptz NOT NULL DEFAULT now()
);

-- A service built from a repository: pushes to branch deploy it.
CREATE TABLE service_repos (
	service_id      text PRIMARY KEY REFERENCES services (id) ON DELETE CASCADE,
	installation_id bigint NOT NULL REFERENCES github_installations (id) ON DELETE CASCADE,
	repo            text NOT NULL,            -- owner/name
	repo_id         bigint NOT NULL,
	branch          text NOT NULL,
	root_dir        text NOT NULL DEFAULT '', -- build from this subdirectory (monorepos)
	previews        boolean NOT NULL DEFAULT false, -- pull requests into branch get previews
	wait_for_ci     boolean NOT NULL DEFAULT false, -- deploy only once its checks pass
	created_at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX service_repos_repo_idx ON service_repos (repo_id, branch);

-- The latest commit per service that's waiting for its checks; a newer push replaces it.
CREATE TABLE pending_commits (
	service_id text PRIMARY KEY REFERENCES services (id) ON DELETE CASCADE,
	git        jsonb NOT NULL, -- the GitCommit to deploy
	reason     text NOT NULL,
	created_at timestamptz NOT NULL DEFAULT now()
);

-- Preview environments made for pull requests. A preview whose base becomes protected
-- is checked for the secrets it copied from it (secrets_checked, github_preview_secrets.go).
CREATE TABLE pr_previews (
	environment_id  text PRIMARY KEY REFERENCES environments (id) ON DELETE CASCADE,
	base_env_id     text NOT NULL REFERENCES environments (id) ON DELETE CASCADE,
	repo_id         bigint NOT NULL,
	pr              integer NOT NULL,
	head_sha        text NOT NULL DEFAULT '',
	secrets_checked boolean NOT NULL DEFAULT true,
	UNIQUE (base_env_id, repo_id, pr)
);

-- The one comment per pull request that lists its previews.
CREATE TABLE pr_comments (
	repo_id    bigint NOT NULL,
	pr         integer NOT NULL,
	comment_id bigint NOT NULL,
	PRIMARY KEY (repo_id, pr)
);

-- Webhook deliveries already handled (GitHub redelivers; each is acted on once).
CREATE TABLE github_deliveries (
	id          text PRIMARY KEY,
	event       text NOT NULL,
	received_at timestamptz NOT NULL DEFAULT now()
);

-- --- Encryption and storage

-- Each workspace's and each account's data key, wrapped (AES-256-GCM) by a platform
-- master key (crypto_keys.go). Deleting a workspace deletes its key, so copies of its
-- data elsewhere (backups of this database, objects) can't be decrypted any more.
CREATE TABLE workspace_keys (
	workspace_id  text PRIMARY KEY REFERENCES workspaces (id) ON DELETE CASCADE,
	master_key_id text NOT NULL,
	wrapped_key   bytea NOT NULL,
	created_at    timestamptz NOT NULL DEFAULT now(),
	rewrapped_at  timestamptz
);

CREATE TABLE user_keys (
	user_id       text PRIMARY KEY REFERENCES users (id) ON DELETE CASCADE,
	master_key_id text NOT NULL,
	wrapped_key   bytea NOT NULL,
	created_at    timestamptz NOT NULL DEFAULT now(),
	rewrapped_at  timestamptz
);

-- Each workspace's bucket in object storage, which its databases' point-in-time
-- archives live in.
CREATE TABLE workspace_storage (
	workspace_id text PRIMARY KEY REFERENCES workspaces (id) ON DELETE CASCADE,
	bucket       text NOT NULL UNIQUE,
	created_at   timestamptz NOT NULL DEFAULT now()
);

-- Point-in-time archives' storage accounts (pitr_storage.go): one per archiving
-- database, limited to its own archive (pitr/<service id>/ in its workspace's bucket),
-- and a read-only one for a restore's source archive until it has recovered. No foreign
-- key to services: a row outlives its database until the account in the store is
-- deleted too.
CREATE TABLE archive_storage (
	service_id    text NOT NULL,
	role          text NOT NULL CHECK (role IN ('archive', 'restore')),
	workspace_id  text NOT NULL REFERENCES workspaces (id) ON DELETE CASCADE,
	access_key    text NOT NULL,
	secret_sealed text NOT NULL,
	created_at    timestamptz NOT NULL DEFAULT now(),
	PRIMARY KEY (service_id, role)
);
