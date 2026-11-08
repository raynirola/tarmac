# Roadmap

The target product model:

```
Workspace / Org ─1:many─► Project ─1:many─► Environment ─1:many─► Service ─1:many─► Deployment
```

| Level | Owns |
|---|---|
| Workspace | Members & roles, billing & usage, integrations, audit log, settings |
| Project | Overview, shared variables & secrets, access & defaults, settings |
| Environment | User-chosen name (e.g. dev, staging, production, preview), default flag, variables & secrets, private networking, protection & approvals, settings |
| Service | Overview, variables & secrets, metrics & alerts, runtime logs, domains & networking, volumes, console, settings |
| Deployment | Details & status, configuration snapshot, build/deploy/runtime/network logs, metrics, cancel, redeploy, rollback |

Service types: **apps and workers** (source → build), **scheduled jobs** (schedule → runs), **databases** (backups, restore, replicas), **caches** (persistence, eviction), **queues** (retries, dead letters), **object storage** (buckets, lifecycle).

Every type except apps, workers and scheduled jobs is an *engine* ([services/api/engines](../services/api/engines)). Adding a database, cache, queue or storage product means adding one file.

## Phase 1: Core hierarchy ✓

Done and tested end to end with a Laravel app: web + queue worker + Postgres + Valkey in production, cloned to staging.

The product's spine. Everything later hangs off it.

- One built-in workspace (`default`). Multi-workspace waits for auth (Phase 4).
- Projects → environments → services → deployments, all addressable by name.
- Environments are named by users, with full CRUD: create, list, rename (URLs follow, nothing restarts), set the default, clone (services and variables, with fresh databases) and delete. Each project has one default environment, which gets the short URLs.
- Service types: **app** (HTTP, public URL), **worker** (no HTTP, must stay running), and engine-backed **database** / **cache** (Postgres, MySQL, Valkey).
- Variables at three levels, project (shared) → environment → service, plus platform variables, with `${{service.KEY}}` references (new databases add theirs to the environment) (`PORT`, `TARMAC_*`).
- Private networking per environment: every service reaches the others by name (`postgres:5432`, `api:8080`).
- A generated domain per app per environment (`web-shop.localhost`, `web-shop-staging.localhost`).
- Deployments keep a configuration snapshot (variables, start command, pre-deploy). **Cancel**, **redeploy** and **rollback** (to an old image *and* its config).
- Start-command override, so one codebase can run as both a web app and a worker.
- Versioned SQL migrations.
- Dashboard and CLI follow the hierarchy. `tarmac link` binds a folder to a project, environment and service.

## Phase 2a: More service types ✓

- **Scheduled jobs**: `cron` services with a UTC schedule, run history and logs, and run now. Runs never overlap and use the live deployment's image and config snapshot.
- **Queue** and **object storage** engines: RabbitMQ, and SeaweedFS (S3-compatible, one bucket per service). Engines can now override their entrypoint and run init commands, like creating the bucket.
- **Volumes** for apps, workers and jobs. Services with volumes stop the old deployment before starting the new one (no two writers), and restart it if the new one fails.
- **Variable references**: `${{postgres.DATABASE_URL}}` and `${{shared.KEY}}`, resolved per environment. Unresolvable references fail the deploy and keep the old version serving.
- **Healthcheck paths**: an app can require a 2xx/3xx from e.g. `/up` before it goes live.

## Phase 2b: Day-2 operations ✓

- **Custom domains** on apps (`tarmac domain add`), routed by the edge alongside generated domains once a DNS TXT record proves ownership (`*.localhost` needs none). Names under `APPS_DOMAIN` are reserved for generated domains.
- **HTTPS** for every domain: the edge issues certificates on demand from a local CA (`tarmac ca` to trust it). Production would use ACME; that comes with the production runtime (phase 5).
- **Replicas**: `tarmac scale 3` runs N containers per deployment; the edge load-balances round-robin. Services with volumes stay at one replica.
- **Network logs**: every request through the edge (host, path, status, duration, replica) is stored in ClickHouse for 7 days; `tarmac requests`, and on the dashboard.
- **Metrics**: CPU, memory and network per container every 15s, plus requests, p95 latency and 5xx per minute; `tarmac metrics`, and sparkline tiles on the dashboard.
- **Alerts**: threshold rules on cpu, memory, error_rate or latency_p95 over a window, checked every minute, with state history and an optional webhook (Slack-compatible `text`).
- **Console**: `tarmac shell` (an interactive TTY, or one command, on any replica; not into managed databases), and a run-a-command console on the dashboard.
- **Hardening** until auth lands: the API listens on 127.0.0.1 only, and refuses non-localhost Host headers (DNS rebinding) and cross-site writes (CSRF).

## Phase 3a: Environment workflows and data safety ✓

- **Protected environments**: every deployment (uploads, redeploys, rollbacks, promotions, and the redeploys variable changes trigger) waits as `awaiting_approval` until approved or rejected, from the CLI or the dashboard. Its plan is saved, so it survives API restarts. Deleting services, the environment or the project, and restoring over a database, are refused until it's unprotected. Without auth anyone can approve; roles (phase 4) will decide who may.
- **Preview environments**: an environment with a lifetime (`tarmac preview pr-42 --from staging --ttl 48h`) is deleted with everything in it once it expires. Previews can't be the default.
- **Promotion and rebuilds**: every upload's source is archived in the platform's object storage. `tarmac promote <deployment> --to production` rebuilds that exact source with the target environment's config (images aren't copied, since builds can bake in config). `tarmac rebuild` does the same in place.
- **Database backups and restore**: Postgres (`pg_dump`) and MySQL (`mysqldump`) through an optional `Backuper` engine interface. Backups go to object storage, on demand or on a UTC schedule with retention, and restore into the same database or another of the same engine, e.g. production data into a preview.

## Phase 3b: Data and engine depth ✓

- **Engine settings**, through an optional `Configurable` engine interface: each engine declares its settings (with defaults and validation) and applies them, live where the server allows (RabbitMQ policies, S3 lifecycle) or by recreating the container on the same data (Valkey arguments).
  - Caches (Valkey): `maxmemory`, `maxmemory-policy` (eviction), `persistence` (aof, rdb, none).
  - Queues (RabbitMQ): `delivery_limit` (retries before dead-lettering; new queues default to quorum queues), `dead_letter_exchange`, `message_ttl`, `max_length`.
  - Storage (SeaweedFS): `object_ttl`, the bucket's lifecycle rule.
- **Read replicas for Postgres**, through an optional `Replicable` interface: `tarmac db replicas db 2` starts hot standbys that clone the primary and stream from it, reachable as `db-replica` (DNS spreads reads), with `DATABASE_READ_URL` and `DB_READ_HOST` injected into linked services.
- **Source archive lifecycle**: archives older than `SOURCE_RETENTION` (default 30 days) are deleted unless a live, waiting or recent deployment uses them. Redeploys and rollbacks keep the archive of the image they reuse, so they can be rebuilt and promoted too.
- **Log lifecycle**: deployment, database operation and job run logs live in `var/logs/<kind>/` and go with their service, environment or project; an hourly sweep also deletes those older than `LOG_RETENTION` (default 90 days), except a live or unfinished deployment's.

Deferred: **point-in-time restore** for Postgres. It needs continuous WAL archiving to object storage from inside the database container (an archive agent such as WAL-G, plus base backups and a restore flow). That's a project of its own and fits better with the production runtime (phase 5). Scheduled `pg_dump` backups (phase 3a) cover restores to a backup's point in time until then.

## Phase 4a: Workspaces and access ✓

- **Authentication**: email and password (bcrypt), dashboard sessions, and API tokens for the CLI and CI (`tarmac login`, `TARMAC_TOKEN`). Only hashes of sessions and tokens are stored. Sign-ins are rate-limited, logout revokes the token, and everything but health and sign-in needs a session or token. Tokens expire (90 days by default, `--days` up to `TARMAC_TOKEN_MAX_DAYS`), can be read-only (`--read-only`: a viewer, no changes), and a token can only make tokens no broader or longer-lived than itself. Open streams, terminals, shells and database tunnels are rechecked every 30s and at once on sign-out, removal, role change or token revocation, and closed when no longer allowed; a user holds at most 20 streams, each following at most 200 topics.
- **Two-factor authentication**, required for every account: authenticator apps (TOTP, several per account, secrets encrypted with a per-account key, each code once), passkeys (WebAuthn, discoverable with user verification, signing in without a password; one relying party per dashboard host) and ten single-use recovery codes. A password or GitHub sign-in waits in a short-lived pending state that only reaches the second-factor and enrollment pages; the API answers with a challenge (`POST /v1/auth/login/second-factor`), and `tarmac login --browser` approves a CLI sign-in from the dashboard (typed code, request details shown, recent sign-in, 30-day token). Enrolling a first factor takes a code emailed to the confirmed address, bound to the sign-in (or its confirmation link); owners are emailed of factor changes, recovery codes used, resets and runs of wrong codes, which are counted per account in the database and lock it for a while. Changing factors, the password or making tokens takes a recent sign-in (10 minutes); operators can reset an account that lost every factor, after a recent sign-in of their own.
- **Workspaces, members and roles**: viewer < developer < admin < owner. Viewers read; developers deploy and change things, and see secrets; admins also approve deployments, protect environments, delete environments and databases, restore backups and manage members; owners also manage admins and owners. The last owner can't leave or be demoted. Invitations are links that work once, for 7 days, for the invited email only. Every account gets a workspace of its own, or joins one by invitation (`TARMAC_SIGNUP=invite` makes signups invitation-only).
- **Isolation**: every project query is scoped to the caller's workspace, and lookups by ID (deployments, runs, backups) return not found across workspaces.
- **Audit log**: every change, and every denied one, with actor, channel (cli, dashboard, api, system), action, target, result and IP. Details carry names, never secrets.
- **Usage metering** per service: CPU core-hours, memory GB-hours, egress, requests and backup storage, from the ClickHouse metrics.

## Phase 4b: Email and notifications ✓

- **Email** over SMTP (`SMTP_ADDR`, `MAIL_FROM`, optional `SMTP_USERNAME`/`SMTP_PASSWORD`). In development it goes to Mailpit, which catches everything at http://localhost:8025.
- **Emailed invitations**: inviting someone emails them the link. The inviter still sees it once, in case the email doesn't arrive.
- **Password reset**: `tarmac password forgot` or the dashboard's "Forgot your password?" emails a link that works once, for an hour (at most 3 an hour and 6 a day per mailbox, every variant of the address together). The response is the same whether or not the email has an account. Resetting confirms the account's email, ends all its dashboard sessions, revokes all its API tokens and marks its GitHub sign-in links unconfirmed: signing in through one again sends the browser to sign in with the password, then asks "Keep signing in with GitHub as X?" (a POST from that browser only), unless GitHub's verified primary email is the account's, and the account page lists the links and removes them. Recovering an account made with someone else's address deletes them. Changing a password does the same as a reset, except for the session or token making the change, and leaves GitHub links alone.
- **Email confirmation**: a password signup gets a link (`/verify/...`, once, for 24 hours; at most 3 an hour and 6 a day per mailbox, and 20 an hour per client and 80 per client network; a mailbox gets at most 3 unconfirmed accounts an hour, and addresses with a domain literal are refused) and confirms with a click on its page, so mail scanners can't. The link confirms plainly only for someone signed in as its account; anyone else must choose a new password, and confirming then signs the account out everywhere and revokes its API tokens, so whoever signed up with someone else's address loses the account when its owner confirms. Confirming joins nothing: invitations are accepted from their links. Until then the account can sign in and use its own workspace, with a banner to resend the link, but can't accept invitations, link GitHub, invite people or create more workspaces, and GitHub sign-in never links to it by email. GitHub signups and the first account start confirmed. With `TARMAC_SIGNUP=invite` the invitation is checked before the account is made, and only operators, the first account and accounts allowed with `just allow-workspaces <email>` can create workspaces (invited people can't). `just verify-email <email>` confirms by hand where mail is off.
- **Notification channels** per workspace: Slack incoming webhooks (readable messages with a link) or generic webhooks (JSON signed with HMAC-SHA256 in `X-Tarmac-Signature`). Each can be limited to some events and one project. Events: `deploy.succeeded`, `deploy.failed`, `deploy.awaiting_approval`, `deploy.approved`, `deploy.rejected`, `alert.firing`, `alert.resolved`, `job.failed`, `backup.failed`. Deliveries are retried three times and recorded; the CLI and dashboard show recent ones and can send a test. Webhooks can't reach private or loopback addresses unless `WEBHOOK_ALLOW_PRIVATE=true` (development).

## Phase 4c: GitHub ✓

Through a GitHub App registered for the platform (`GITHUB_*` in `.env`). Its webhooks reach a local API through a relay (smee.io) or a tunnel.

- **Connecting**: an admin installs the app from the workspace page. GitHub returns to `/github/setup`, and the platform has them authorize with GitHub and checks they can see that installation before connecting it, since anyone can type an installation ID into that URL. If the app asks for authorization during installation, GitHub returns to the callback instead; the platform makes the same check, then asks an admin to confirm with a click, so a link can't connect someone else's installation. An installation belongs to one workspace.
- **Push-to-deploy**: `tarmac github link owner/repo [--branch main] [--dir apps/web]` (or the service page) links a service to a branch and deploys its latest commit. Every push to the branch then builds and deploys it through the same path as `tarmac deploy`: the commit's tarball becomes the deployment's source archive, so it can be rebuilt and promoted. Each deploy reports a commit status (pending, live, failed, waiting for approval) linking to the deployment or the live URL, and the deployment shows its commit.
- **Pull request previews**: links with `--previews` give each pull request into the branch a `pr-<number>` environment cloned from the linked one, deployed on every push to the PR, and deleted when it closes (or 7 days after its last push). One comment on the PR lists the preview URLs. PRs from forks get no preview, since a preview inherits the project's variables.
- **GitHub Deployments**: each deploy from GitHub is also a GitHub deployment to an environment named `project/env/service`, so commits and pull requests get a "View deployment" button for the live URL. Previews are transient environments, marked inactive when they're deleted.
- **Control**: `[skip deploy]` (or `[skip ci]`) in a push's commit message skips it; `--wait-for-ci` holds pushes until the commit's check suites (GitHub Actions and other CI apps) finish, deploying if they pass and reporting a failed status if not; `tarmac github deploy [ref]` deploys a branch, tag or commit on demand.
- **Sign in with GitHub**, in the dashboard and from the CLI (`tarmac login --github`, GitHub's device flow; the platform holds the device code and returns a tarmac token). A linked GitHub account signs in; otherwise one with a verified primary email matching an account is linked to it; otherwise a new account without a password is made (it can set one with a password reset), joining the workspaces that invited that email. `TARMAC_SIGNUP=invite` applies.
- Webhooks are verified against the webhook secret, and each delivery is acted on once.

## Builds and logs ✓

- **Build caching**: BuildKit reuses unchanged layers, and the deploy log reports how many steps came from the cache. Railpack's cache directories (npm, pip, composer, `.next/cache`, apt...) are named per environment, and each environment builds in its own builder, so no other environment (a PR preview, a development environment), project or workspace can plant cache entries a production build reads.
- **Retention**: hourly, deployment images are deleted except what's live, in flight or waiting for approval, and each service's latest 5 (older ones can't be rolled back to; their source can be rebuilt). Build cache older than a week goes, and it's capped at `BUILD_CACHE_MAX` (default 10GB).
- **Log search**: every platform container's output (apps, workers, job runs, databases) is collected into ClickHouse and kept 7 days, surviving redeploys. `tarmac logs --search <text> [--since 6h] [--stream stderr] [--all]` and the service page's search box find lines across deployments and replicas, or a whole environment.

## Phase 4d: Billing (paused)

Needs Stripe (test-mode keys to start).

- **Plans, prices and spend limits** on top of 4a's usage, invoiced through Stripe, with usage alerts through 4b's channels.

## Phase 5a: Encryption at rest and point-in-time restore ✓

- **Envelope encryption**: a master key (`TARMAC_MASTER_KEYS`, else `var/keys/master.key`, made on first start) wraps a data key per workspace. Those keys encrypt, with AES-256-GCM bound to the workspace and the kind of value: variable values, database credentials, deployment config snapshots and saved approval plans, notification and alert webhook URLs and signing secrets. Backups and source archives in object storage are encrypted in 64KiB authenticated chunks. An unsealed value or object is refused.
- **Rotation**: list a new master key first and keep the old one; on start, workspace keys are rewrapped (data isn't re-encrypted). Once rewrapped, the old key can go.
- **Crypto-shredding**: deleting a workspace deletes its key, so its data left in database backups or object storage can't be decrypted.
- **Point-in-time restore for Postgres** (`tarmac db pitr db on`), through an optional `PointInTime` engine interface: WAL-G (pinned, checksum-verified) in the database's image ships the write-ahead log to object storage continuously (at most a minute behind, `archive_timeout`), encrypted with a key derived from the workspace's; base backups are taken daily and a week is kept. `tarmac db restore db --to-time "2026-11-04 08:39:09" [--into name] [--to-env env]` (or the database page) makes a new database recovered to that moment, which archives on its own from then on; the original keeps running. Turning it off, or deleting the database, deletes the archive.

## Phase 5b: Platform hardening ✓

- **KMS**: with `TARMAC_KMS_ADDR`, workspace keys are wrapped by a transit key in OpenBao (compose's `kms`, Raft storage), which never leaves it; the platform holds a token that can only encrypt, decrypt and rewrap with that key, and each wrap is bound to its workspace (derived keys). Locally the platform initializes and unseals OpenBao (its unseal key and root token in `var/kms/`, owner-only); in production it would auto-unseal and the platform would get `TARMAC_KMS_TOKEN`. Keys wrapped by a local master key moved to the KMS on start; rotating the KMS key (`transit/keys/tarmac-master/rotate`) and restarting rewraps every workspace key inside the KMS.
- **Storage accounts**: the platform signs its object storage requests (SigV4, checked against AWS's published example) with admin credentials (`S3_ACCESS_KEY`/`S3_SECRET_KEY`), and the store refuses anonymous requests. Each workspace gets a bucket; each database's point-in-time archive gets an account limited to its own prefix there (a restore reads its source with a read-only one, deleted once it has recovered), so from inside a database container those credentials reach no other archive, the platform's backups or source archives, or another workspace's bucket. The workspace-wide account used before is deleted once no database runs with it. A major upgrade's temporary server runs alone on an internal network, not Docker's default bridge.
- **Builders**: each environment builds in its own BuildKit container (`moby/buildkit:v0.34.0`), so build caches, including cache mounts in users' own Dockerfiles, are never shared between environments; each builder's cache is capped (`BUILD_CACHE_MAX_PER_WORKSPACE`, default 5GB) and a builder runs only while it builds (stopped as its last build ends, its cache kept in its state volume); a workspace keeps at most `BUILDERS_PER_WORKSPACE` builders (default 4), removing the least recently used with their cache, and a builder is removed after a day without builds or when its environment is deleted; a workspace runs at most `BUILD_CONCURRENCY_PER_WORKSPACE` builds at once (default 2) and queues the rest. Build tools (docker, buildx, Railpack) run with a minimal environment, never the API's; service variables reach builds only as BuildKit secrets passed in buildx's environment under platform names (values too large for that go in 0600 files in a private directory, cleared at start-up). Builders pull public images through pull-through mirrors of ghcr.io and Docker Hub (content-addressed, so safe to share), which cut a new workspace's first build from ~200s to ~60s; later builds reuse the workspace's cache (a code change rebuilds in ~6s).
- **Network exposure**: the platform's services (Postgres, NATS, ClickHouse, Valkey, the KMS, the registry, Mailpit) are bound to the VM's loopback, so app and database containers can no longer reach them through the Docker gateway (they could reach the platform database before). Apps' and databases' published ports are loopback-only too, so other containers can't bypass the edge router or reach another workspace's database. Only object storage (authenticated) and the image mirrors are reachable from containers.
- **Node network policy** (after the 2026-11-07 security review): loopback binding wasn't enough, since Lima's host gateway (192.168.5.2) leads to the Mac's loopback and remote nodes publish on their own address. Every node (local and remote) now gets iptables rules from a short-lived privileged helper, re-applied when it reconnects and every 5 minutes: containers (apps, jobs, build steps, databases) can't start connections to the node's own addresses, the networks the node sits on and their gateways (the host gateway, the SSH host's relays, other nodes), link-local addresses or `TARMAC_EGRESS_DENY`; replies, DNS, the internet and, for builders, the image mirrors still work. Databases reach object storage for point-in-time archives only through a per-node storage network and relay (`tarmac-storage:18333`), and the store refuses to run anonymous unless `S3_ALLOW_ANONYMOUS=true`. It also holds for connections a container opened before the rules went in. Each node saves the rules with a boot-time unit (systemd, which Docker then requires, or OpenRC) that restores them before Docker restarts its containers, and the platform checks every minute that they are still there. Its state is in `tarmac nodes` and, for operators, `/healthz` (others see one ok or not ok); `TARMAC_NETWORK_POLICY=off` skips it. `TARMAC_HELPER_IMAGE` pins the privileged helper by digest.
- **Service passwords** (2026-11-07 review, issues 1 and 3): Postgres, NATS, ClickHouse and Valkey each have a generated password (`scripts/env-keys.sh`); the API and edge refuse to start without them unless `PLATFORM_ALLOW_INSECURE=true`. Every registry push and pull authenticates, so a container that reaches a relay, or a public registry that redirects a node's pull into it, gets nothing; a node never pulls a platform-built image by name. Builds and every other tool use the credential-free `var/docker`.
- **Registry tokens** (2026-11-08, issue 1 follow-up): the registry runs with token auth instead of one platform-wide account. Builds are named `tarmac/<workspace>/<service>:<deployment>`; the API signs short-lived ES256 tokens (key under `var/registry-key`, certificate mounted into the registry) naming exact repositories, a workspace's subject only its own namespace. Each transfer pushes with a token for the image's one repository and hands the node's Docker a pull-only token for it in `X-Registry-Auth`, so no node or docker config holds a credential; GC uses a scope only the API mints (list, read, delete; never push). No token endpoint is served (the registry's realm is a placeholder); shared platform images are an explicit list (the engines' archiver images); a refused token fails the transfer and shows in `/healthz`.

## Phase 5c: Multiple hosts ✓

- **Nodes and clusters**: remote nodes are listed in `var/nodes.json` (see `deploy/nodes.example.json`); a cluster is a set of nodes on one private network. `local` is this host (bridge networks); a Swarm cluster uses attachable overlay networks, so services reach each other by name across nodes. Each environment lives in one cluster (`tarmac env create staging --cluster mini`); new ones go to `default_cluster`, existing ones stayed local. `tarmac nodes` lists them (for the platform's operators, set with `just operator <email>`).
- **Scheduling**: replicas spread across a cluster's reachable nodes (fewest of the deployment's replicas first, then the most free memory); databases, read replicas and apps with volumes stay on the node holding their data; job runs go where there's room. Images are built here and copied to the nodes that run them.
- **Everything works on any node**: health checks, the edge router (through a SOCKS proxy), logs and log search, metrics, the console, backups and restores, point-in-time archives (through a relay to object storage) and restores (which may land on another node), and teardown.
- **Connection**: one supervised SSH connection from the control plane carries each node's Docker socket, the SOCKS proxy and the storage relay, and reconnects (with backoff) if it drops; nodes are marked unreachable meanwhile. Tested with three Colima VMs on a second Mac (an M2 Pro Mac mini), on Lima's `user-v2` network.
- Docker's `--format` output loses trailing tabs when trimmed, which dropped containers without labels from the log collector and the metrics sampler (unseen with many containers on one host); short lines are now padded.

In production, nodes would share a private network with the control plane (no tunnel), images would go through a registry with layer dedupe instead of `docker save`/`load`, and a node agent would report capacity and health.

## Realtime updates ✓

Design: [system design §4.11](../../tarmac-paas-system-design.md). One WebSocket per client (`GET /v1/stream`) multiplexes topics: `deployment:<id>`, `deploy-logs:<id>`, `service:<id>`, `service-logs:<id>`, `environment:<id>`, `run:<id>`, `run-logs:<id>`.

- **State** comes from Postgres: a trigger on deployments, services, job runs and backups notifies `tarmac_changes` on every status or error change, whatever code made it; each API instance listens and fans the new state out.
- **Logs** come from NATS: the process writing a build/deploy or run log publishes each chunk with its byte offset, and the log collector publishes containers' output. A subscriber joining mid-deploy gets the file from its offset and then live chunks, with no gaps or duplicates (checked byte for byte against the file, for early and late joiners).
- **Security**: topics are authorized at subscribe with the same workspace visibility as reads (another workspace's IDs aren't found); the handshake needs a session or token, and refuses other sites' origins.
- **Dashboard**: deployment, run, service and environment pages update in place (logs appended, badges changed) and reload once when something finishes; without WebSockets they reload every few seconds as before.
- **CLI**: `tarmac deploy`, `tarmac redeploy`, `tarmac db restart` and point-in-time restores follow the stream, falling back to polling.

## Scaling and product depth ✓

- **In-place scaling**: `tarmac scale` adds replicas (health-checked before they get traffic) or removes them (out of the route, then drained) without a redeploy. The edge retries another replica when one refuses a connection, or for bodiless GETs.
- **Rolling deploys and draining**: new replicas replace old ones in the route one at a time; the previous deployment is stopped gracefully, never killed with requests in flight. Checked with 564 requests during a 3-replica redeploy: all 200.
- **Autoscaling** (`scaling.go`): every 30 seconds, CPU per replica (against its limit) and requests per second from ClickHouse set a desired count within the bounds; up at once (one-minute cooldown), down one at a time after five minutes of low load. A deploy in progress is never interrupted: the autoscaler skips that round.
- **Scale to zero**: idle apps (no requests for `sleep_after`) are stopped and their route marked sleeping; the edge asks the API over NATS (`tarmac.wake`) to start them and holds the request until they answer. Woken in ~0.5 s on a remote node. Concurrent requests share one wake-up; a container that can't be restarted is recreated.
- **Prebuilt images**: `tarmac deploy --image`; nodes pull public images themselves, retried, and rollbacks pull them again.
- **Superseded deploys**: a queued deploy is skipped when a newer one replaces what it would run (new code, an image or a rollback; config changes always apply).
- **PgBouncer**: a pooler per Postgres database, recreated when its settings change, removed with it.
- **Branching**: environment clones and previews can copy their databases' data (dump piped into restore, across nodes), recorded on the row so a restart mid-provisioning still copies it.
- **OpenAPI**: generated from the router; `TestOpenAPIFile` keeps `docs/openapi.json` current.

Not yet: GitHub PR previews with data (they start empty), private registries for `--image`, pruning pulled images, and SDKs or a Terraform provider built from the OpenAPI document.

## Phase 5d: Firecracker (next)

Apps run as Firecracker microVMs instead of containers: OCI images converted to root filesystems, a small init, tap networking, and a node agent starting and stopping them. Firecracker needs Linux with KVM: bare-metal servers in production; locally, this Mac's VM (nested virtualization needs an M3 or later, so not the M2 Pro mini).

## Deferred

Real domains with automatic certificates (ACME), and an anycast edge across regions: they need public DNS and reachable IPs, which a local setup doesn't have.
