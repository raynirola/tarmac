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
- Environments are named by users, with full CRUD: create, list, rename (URLs follow, nothing restarts), set the default, clone (services, variables and links, with fresh databases) and delete. Each project has one default environment, which gets the short URLs.
- Service types: **app** (HTTP, public URL), **worker** (no HTTP, must stay running), and engine-backed **database** / **cache** (Postgres, MySQL, Valkey).
- Variables at three levels, project (shared) → environment → service, plus linked services and platform variables (`PORT`, `NEO_*`).
- Private networking per environment: every service reaches the others by name (`postgres:5432`, `api:8080`).
- A generated domain per app per environment (`web-shop.localhost`, `web-shop-staging.localhost`).
- Deployments keep a configuration snapshot (variables, start command, pre-deploy). **Cancel**, **redeploy** and **rollback** (to an old image *and* its config).
- Start-command override, so one codebase can run as both a web app and a worker.
- Versioned SQL migrations.
- Dashboard and CLI follow the hierarchy. `neo link` binds a folder to a project, environment and service.

## Phase 2a: More service types ✓

- **Scheduled jobs**: `cron` services with a UTC schedule, run history and logs, and run now. Runs never overlap and use the live deployment's image and config snapshot.
- **Queue** and **object storage** engines: RabbitMQ, and SeaweedFS (S3-compatible, one bucket per service). Engines can now override their entrypoint and run init commands, like creating the bucket.
- **Volumes** for apps, workers and jobs. Services with volumes stop the old deployment before starting the new one (no two writers), and restart it if the new one fails.
- **Variable references**: `${{postgres.DATABASE_URL}}` and `${{shared.KEY}}`, resolved per environment. Unresolvable references fail the deploy and keep the old version serving.
- **Healthcheck paths**: an app can require a 2xx/3xx from e.g. `/up` before it goes live.

## Phase 2b: Day-2 operations ✓

- **Custom domains** on apps (`neo domain add`), routed by the edge alongside generated domains.
- **HTTPS** for every domain: the edge issues certificates on demand from a local CA (`neo ca` to trust it). Production would use ACME; that comes with the production runtime (phase 5).
- **Replicas**: `neo scale 3` runs N containers per deployment; the edge load-balances round-robin. Services with volumes stay at one replica.
- **Network logs**: every request through the edge (host, path, status, duration, replica) is stored in ClickHouse for 7 days; `neo requests`, and on the dashboard.
- **Metrics**: CPU, memory and network per container every 15s, plus requests, p95 latency and 5xx per minute; `neo metrics`, and sparkline tiles on the dashboard.
- **Alerts**: threshold rules on cpu, memory, error_rate or latency_p95 over a window, checked every minute, with state history and an optional webhook (Slack-compatible `text`).
- **Console**: `neo shell` (an interactive TTY, or one command, on any replica or a database), and a run-a-command console on the dashboard.
- **Hardening** until auth lands: the API listens on 127.0.0.1 only, and refuses non-localhost Host headers (DNS rebinding) and cross-site writes (CSRF).

## Phase 3a: Environment workflows and data safety ✓

- **Protected environments**: every deployment (uploads, redeploys, rollbacks, promotions, and the redeploys variable changes trigger) waits as `awaiting_approval` until approved or rejected, from the CLI or the dashboard. Its plan is saved, so it survives API restarts. Deleting services, the environment or the project, and restoring over a database, are refused until it's unprotected. Without auth anyone can approve; roles (phase 4) will decide who may.
- **Preview environments**: an environment with a lifetime (`neo preview pr-42 --from staging --ttl 48h`) is deleted with everything in it once it expires. Previews can't be the default.
- **Promotion and rebuilds**: every upload's source is archived in the platform's object storage. `neo promote <deployment> --to production` rebuilds that exact source with the target environment's config (images aren't copied, since builds can bake in config). `neo rebuild` does the same in place.
- **Database backups and restore**: Postgres (`pg_dump`) and MySQL (`mysqldump`) through an optional `Backuper` engine interface. Backups go to object storage, on demand or on a UTC schedule with retention, and restore into the same database or another of the same engine, e.g. production data into a preview.

## Phase 3b: Data and engine depth ✓

- **Engine settings**, through an optional `Configurable` engine interface: each engine declares its settings (with defaults and validation) and applies them, live where the server allows (RabbitMQ policies, S3 lifecycle) or by recreating the container on the same data (Valkey arguments).
  - Caches (Valkey): `maxmemory`, `maxmemory-policy` (eviction), `persistence` (aof, rdb, none).
  - Queues (RabbitMQ): `delivery_limit` (retries before dead-lettering; new queues default to quorum queues), `dead_letter_exchange`, `message_ttl`, `max_length`.
  - Storage (SeaweedFS): `object_ttl`, the bucket's lifecycle rule.
- **Read replicas for Postgres**, through an optional `Replicable` interface: `neo db replicas db 2` starts hot standbys that clone the primary and stream from it, reachable as `db-replica` (DNS spreads reads), with `DATABASE_READ_URL` and `DB_READ_HOST` injected into linked services.
- **Source archive lifecycle**: archives older than `SOURCE_RETENTION` (default 30 days) are deleted unless a live, waiting or recent deployment uses them. Redeploys and rollbacks keep the archive of the image they reuse, so they can be rebuilt and promoted too.

Deferred: **point-in-time restore** for Postgres. It needs continuous WAL archiving to object storage from inside the database container (an archive agent such as WAL-G, plus base backups and a restore flow). That's a project of its own and fits better with the production runtime (phase 5). Scheduled `pg_dump` backups (phase 3a) cover restores to a backup's point in time until then.

## Phase 4a: Workspaces and access ✓

- **Authentication**: email and password (bcrypt), dashboard sessions, and API tokens for the CLI and CI (`neo login`, `NEO_TOKEN`). Only hashes of sessions and tokens are stored. Sign-ins are rate-limited, logout revokes the token, and everything but health and sign-in needs a session or token.
- **Workspaces, members and roles**: viewer < developer < admin < owner. Viewers read; developers deploy and change things, and see secrets; admins also approve deployments, protect environments, delete environments and databases, restore backups and manage members; owners also manage admins and owners. The last owner can't leave or be demoted. Invitations are links that work once, for 7 days, for the invited email only. The first account owns the built-in workspace; later ones get their own, or join by invitation (`NEO_SIGNUP=invite` makes signups invitation-only).
- **Isolation**: every project query is scoped to the caller's workspace, and lookups by ID (deployments, runs, backups) return not found across workspaces.
- **Audit log**: every change, and every denied one, with actor, channel (cli, dashboard, api, system), action, target, result and IP. Details carry names, never secrets.
- **Usage metering** per service: CPU core-hours, memory GB-hours, egress, requests and backup storage, from the ClickHouse metrics.

## Phase 4b: Email and notifications ✓

- **Email** over SMTP (`SMTP_ADDR`, `MAIL_FROM`, optional `SMTP_USERNAME`/`SMTP_PASSWORD`). In development it goes to Mailpit, which catches everything at http://localhost:8025.
- **Emailed invitations**: inviting someone emails them the link. The inviter still sees it once, in case the email doesn't arrive.
- **Password reset**: `neo password forgot` or the dashboard's "Forgot your password?" emails a link that works once, for an hour (at most 3 requests an hour per account). The response is the same whether or not the email has an account. Resetting ends the account's dashboard sessions; API tokens keep working.
- **Notification channels** per workspace: Slack incoming webhooks (readable messages with a link) or generic webhooks (JSON signed with HMAC-SHA256 in `X-Neo-Signature`). Each can be limited to some events and one project. Events: `deploy.succeeded`, `deploy.failed`, `deploy.awaiting_approval`, `deploy.approved`, `deploy.rejected`, `alert.firing`, `alert.resolved`, `job.failed`, `backup.failed`. Deliveries are retried three times and recorded; the CLI and dashboard show recent ones and can send a test. Webhooks can't reach private or loopback addresses unless `WEBHOOK_ALLOW_PRIVATE=true` (development).

## Phase 4c: GitHub (next)

Needs a GitHub App registered for the platform (its ID, private key and webhook secret), and a public URL or tunnel for GitHub's webhooks.

- **Push-to-deploy**: connect a repository and branch to a service; pushes build and deploy it, using the same build path as `neo deploy`.
- **Pull request previews**: each PR gets a preview environment (built on 3a's previews), with its URL commented on the PR, deleted when the PR closes.
- **Sign in with GitHub**, alongside email and password.

## Phase 4d: Billing

Needs Stripe (test-mode keys to start).

- **Plans, prices and spend limits** on top of 4a's usage, invoiced through Stripe, with usage alerts through 4b's channels.

## Phase 5: Production runtime

Also: point-in-time restore for Postgres (continuous WAL archiving).

From the [system design](../../neocloud-paas-system-design.md): Firecracker microVMs, a multi-host scheduler, anycast edge, regional cells, and encryption of secrets at rest.
