# neocloud

A developer cloud platform (PaaS) in the style of Railway and Laravel Cloud: point it at your app's folder, and it builds it, runs it and gives it a URL. Design: [../neocloud-paas-system-design.md](../neocloud-paas-system-design.md).

```bash
cd my-app
neo deploy
# ==> no Dockerfile found, detecting the app with Railpack
#   ↳ Detected Node
# ==> building image
# ==> starting container neo-my-app-c922fa23f5
# ==> waiting for the app to answer HTTP on $PORT (8080)
# ✓ my-app is live at http://my-app.localhost
```

## What works today

- **`neo deploy`**: uploads the folder (honors `.gitignore`), builds it and puts it live at `http://<app>.localhost`.
- **Builds**: your `Dockerfile` if there is one, otherwise language auto-detection with [Railpack](https://railpack.com) (Node, Python, PHP/Laravel via FrankenPHP, Go, Ruby, Rust, Java, static sites, ...). Cached rebuilds take seconds.
- **Zero-downtime redeploys**: the new version must answer HTTP before traffic switches to it. Then the old one is stopped. A failed deploy leaves the current version serving.
- **Crash detection**: an app that exits or never listens on `$PORT` fails the deploy, and its output appears in the deploy log.
- **Environment variables**: `neo env set KEY=value` redeploys the live image with the new values in seconds, with no rebuild.
- **Managed databases**: Postgres, MySQL and Valkey (Redis-compatible). `neo db create postgres --attach my-app` provisions one, puts it on the app's private network and injects its connection variables (`DATABASE_URL`, plus `DB_*` for Laravel, `REDIS_*`, ...), then redeploys the app.
- **Pre-deploy command**: e.g. migrations, run in a one-off container with the app's env before traffic switches. If it fails, the old version keeps serving.
- **Dashboard** at http://localhost:8080: apps, databases, live URLs, deploy history, build logs, app logs, env sources.
- **`neo apps`**, **`neo logs [-f] <app>`**, **`neo destroy <app>`**, **`neo status`**.
- Apps keep serving if the API is down: the edge router works from the last routes it received.

**Your app's one requirement:** listen for HTTP on the port in the `PORT` environment variable.

## Not built yet

GitHub push-to-deploy, custom domains and HTTPS, multiple instances and autoscaling, background workers and cron, database backups, user accounts and teams, billing, encryption of env values and credentials at rest, and Firecracker isolation (apps run as Docker containers for now).

## Databases and environment

```bash
neo db types                                   # postgres, mysql, valkey (+ versions)
neo db create postgres --attach my-app         # provision, attach, redeploy my-app
neo db create valkey cache --attach my-app     # a second database on the same app
neo db attach shop-db --app my-app --prefix SHOP   # SHOP_DATABASE_URL, SHOP_DB_HOST, ...
neo db info my-app-postgres                    # connection URL for psql/TablePlus on your Mac
neo db detach shop-db --app my-app
neo db destroy shop-db                         # asks you to type the name

neo env --app my-app                           # every variable and where it comes from
neo env set --app my-app APP_KEY=base64:...    # set and redeploy
neo config set --app my-app pre-deploy "php artisan migrate --force"
```

- Each app has a private network. Attached databases join it under their own name (`my-app-postgres:5432`), and nothing else can reach them.
- If two attached databases would set the same variable (Postgres and MySQL both set `DB_HOST`), attaching the second is refused until you give it a `--prefix`.
- App variables override database variables. `PORT` is reserved.
- Railpack builds see the app's variables as BuildKit secrets, as on Railway, because frameworks like Laravel cache config at build time. The catch: such a cache can end up in the image. `RAILPACK_*` variables configure the build.
- **Laravel** works with no setup beyond an `APP_KEY`: attach Postgres or MySQL, deploy, and Railpack's start script runs the migrations.

### Adding a database type

Database types live in [services/api/engines](services/api/engines). To add one (MongoDB, ClickHouse, ...), write one file that implements `Engine`: its image and versions, how to generate credentials, its ready check, and the variables it injects into apps. Then register it in `init`. Provisioning, networking, attach/detach, env injection, the API, CLI and dashboard are shared and don't change. Engines can also implement `BuildHinter` to ask for build-time extras, the way Postgres asks for PHP's `pdo_pgsql`.

```go
func init() { engines.Register(mongo{}) }

type mongo struct{}

func (mongo) Type() string       { return "mongo" }
func (mongo) Versions() []string { return []string{"8"} }
func (mongo) Container(version string, c Credentials) Container {
	return Container{Image: "mongo:" + version, Port: 27017, DataDir: "/data/db", Env: ...}
}
// ... Name, NewCredentials, ReadyCheck, URL, AppEnv
```

## Run it

Needs macOS on Apple Silicon (M3+ for the Firecracker experiments; everything else works on any M-series chip).

```bash
just bootstrap   # brew bundle, Railpack, .env
just vm-up       # Linux VM (Colima) that runs Docker and the apps
just up          # Postgres, NATS, Temporal, ClickHouse, Valkey, registry, S3
just dev         # API + dashboard on :8080, edge router on :80
```

Then deploy one of the examples, or any app of yours:

```bash
.tools/bin/neo deploy examples/node-hello     # Node, auto-detected
.tools/bin/neo deploy examples/php-hello      # PHP, auto-detected (FrankenPHP)
.tools/bin/neo deploy examples/docker-hello   # Dockerfile
.tools/bin/neo deploy examples/node-db        # then: neo db create postgres --attach node-db
.tools/bin/neo deploy ~/code/my-laravel-app
```

Add `.tools/bin` to your `PATH` to run plain `neo` from any folder:

```bash
export PATH="$HOME/Developer/ideas/neocloud/.tools/bin:$PATH"
```

## How it works

```
neo deploy ──tar.gz──► API (:8080) ── records project + deployment in Postgres
                         │
                         ├─ build:  Dockerfile → docker build
                         │          otherwise  → railpack prepare → BuildKit
                         ├─ run:    docker run in the Colima VM, PORT=8080, 512 MB / 1 CPU
                         ├─ check:  wait for an HTTP response (or a crash)
                         └─ route:  NATS KV "routes": app → 127.0.0.1:<port>
                                          │ (watched)
browser ── http://<app>.localhost ──► edge router (:80) ──► app container
```

| Code | What it is |
|---|---|
| [services/api](services/api) | Control-plane API, deploy pipeline, databases, dashboard |
| [services/api/engines](services/api/engines) | Database types: one file each |
| [services/edge](services/edge) | Edge router: `<app>.localhost` → the live container |
| [cli](cli) | `neo` CLI |
| [examples](examples) | Sample apps |
| [scripts](scripts) | Railpack install, Firecracker setup and smoke test |

Build workspaces and deploy logs are kept in `var/` (gitignored).

## Local services

| Service | Port(s) | Notes |
|---|---|---|
| Dashboard / API | 8080 | |
| Edge router | 80 | serves `*.localhost` |
| Postgres 18 | 5432 | `neo` / `neo`, db `neo`; `just psql` |
| NATS (JetStream) | 4222, monitor 8222 | holds the routes bucket |
| Temporal dev server | 7233, UI http://localhost:8233 | not used by deploys yet |
| ClickHouse | 8123, 9000 | `neo` / `neo` |
| Valkey | 6379 | |
| OCI registry | 5050 | 5000 is taken by macOS AirPlay |
| SeaweedFS S3 | 8333, 9333 | no auth locally |

The justfile sets `DOCKER_CONFIG=./.docker` and `DOCKER_HOST` to the Colima socket, so recipes don't depend on (or change) `~/.docker`. To use the plain `docker` CLI outside `just`:

```bash
export DOCKER_CONFIG=$PWD/.docker DOCKER_HOST=unix://$HOME/.colima/neo/docker.sock
```

## Firecracker (future app runtime)

`just fc-setup` installs Firecracker in the VM, and `just fc-smoke` boots a microVM to its login prompt. Kernel and rootfs come from Firecracker's CI bucket, which lags releases, so the script falls back to the newest CI version that has them. Apps will move from containers to microVMs in a later phase.

## Everyday commands

`just dev` / `just up` / `just down` / `just reset` (wipes data) / `just logs [svc]` / `just ps` / `just vm-ssh` / `just vm-down`
