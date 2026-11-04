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
- **Dashboard** at http://localhost:8080: apps, live URLs, deploy history, build logs, app logs.
- **`neo apps`**, **`neo logs [-f] <app>`**, **`neo destroy <app>`**, **`neo status`**.
- Apps keep serving if the API is down: the edge router works from the last routes it received.

**Your app's one requirement:** listen for HTTP on the port in the `PORT` environment variable.

## Not built yet

Environment variables and secrets, managed databases (Postgres/Redis per app), GitHub push-to-deploy, custom domains and HTTPS, multiple instances and autoscaling, background workers and cron, user accounts and teams, billing, and Firecracker isolation (apps run as Docker containers for now).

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
| [services/api](services/api) | Control-plane API, deploy pipeline, dashboard |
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
