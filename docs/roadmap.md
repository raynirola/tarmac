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

## Phase 3: Environment workflows and data safety

- **Preview environments**: one per pull request, auto-deleted (needs the Git integration from Phase 4, or CLI-driven before then).
- **Protection & approvals**: protected environments need an approval to deploy or change variables.
- **Database backups, restore and replicas**: scheduled snapshots and WAL archiving to object storage, point-in-time restore, read replicas.
- **Cache** persistence and eviction policies, **queue** retries and dead letters, **bucket** lifecycle rules, all as engine settings.
- Promote a deployment from staging to production (same image).

## Phase 4: Workspace, access and business (deferred)

- **Authentication**: users, sessions, API tokens, SSO later.
- **Workspaces, members & roles**, project access and defaults.
- **Audit log** of every change, by actor.
- **Integrations**: GitHub app (push-to-deploy, PR previews), Slack and webhooks.
- **Billing & usage**: per-second metering of CPU, memory, storage and egress; plans; spend limits.

## Phase 5: Production runtime

From the [system design](../../neocloud-paas-system-design.md): Firecracker microVMs, a multi-host scheduler, anycast edge, regional cells, and encryption of secrets at rest.
