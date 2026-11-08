# tarmac

A developer cloud platform (PaaS) in the style of Railway and Laravel Cloud: point it at your app's folder, and it builds it, runs it and gives it a URL, along with databases, caches, workers and environments. Design: [../tarmac-paas-system-design.md](../tarmac-paas-system-design.md). Roadmap: [docs/roadmap.md](docs/roadmap.md).

```bash
cd my-app
tarmac deploy
# Deploying ~/code/my-app to my-app/production/my-app (59 files)
# ==> no Dockerfile found, detecting the app with Railpack
# ==> building image
# ==> starting app tarmac-svc_3f9a1c2b7e-c922fa23f5 with 9 variables
# ==> waiting for the app to answer HTTP on $PORT (8080)
# ✓ my-app is live at http://my-app.localhost
```

## Getting started

Sign up first; each account gets a workspace of its own:

```bash
tarmac signup --email you@example.com      # prompts for a password, then sets up an authenticator app; or open http://tarmac.localhost:8080
tarmac whoami
```

Every account has two-factor authentication: after the password (or GitHub) comes a code from an authenticator app, or a passkey, which alone is enough; signing up confirms your email, then sets one up (an account's first factor always takes a code emailed to its address, so a password alone can't add one) and shows ten single-use recovery codes. You're emailed whenever a factor is added or removed, a recovery code is used, an operator resets your account, or many wrong codes are entered. Then `tarmac login` on other machines (it asks for the code; `tarmac login --browser` approves the sign-in in the dashboard instead, for passkeys: type the code it shows there, after a recent sign-in, and its token lasts 30 days), and an API token (`tarmac tokens create github-actions`, used as `TARMAC_TOKEN`) in CI. Making tokens, changing the password and changing second factors take a sign-in from the last 10 minutes. A token made from the CLI expires no later than your login; make longer-lived ones in the dashboard. Wrong codes count against the account, and many in a row lock it for a while. An account that lost every factor and recovery code is reset by an operator (`tarmac operator reset-2fa <email>`, after a recent sign-in), is emailed, and sets up a new one at its next sign-in with a code emailed to it. Updating to this ended every session and API token made before it: sign in again, set up a second factor, and replace CI tokens.

## The model

```
Workspace ─► Project ─► Environment ─► Service ─► Deployment
 (default)    shop       production     web (app)        live, superseded, rollback of ...
                         staging        worker (worker)
                                        postgres (database)
                                        cache (cache)
```

- **Projects** hold **environments**, which you name however you like (`production`, `qa`, `alice-dev`...). The first one, `production` unless you pick another name, is the project's **default**: its apps get the short URLs, and commands use it when you don't pass `-e`.
- **Services** live in an environment. They're **apps** (HTTP on `$PORT`, public URL), **workers** (no HTTP, must keep running), **scheduled jobs** (`cron`: run to completion on a schedule), or engine-backed **databases**, **caches**, **queues** and **object storage**.
- Each environment has a **private network**: services reach each other by name (`postgres:5432`, `api:8080`), and other environments can't reach them at all.
- Apps get a URL per environment: `web-shop.localhost` in the default environment, `web-shop-staging.localhost` in `staging`. A service named after its project gets just `shop.localhost`. URLs follow when you rename an environment or change the default.
- **Deployments** keep a **configuration snapshot**: the variables, start command and pre-deploy command they ran with. You can **cancel** one, **redeploy**, or **roll back** to an old image *with* its old config.
- **Workspaces** hold projects and members. Roles: viewers read; developers deploy and change things; admins also approve deployments, protect environments, delete environments and databases, restore backups and manage members; owners also manage admins and owners.

## What works today

- **`tarmac deploy`** uploads a folder (honoring `.gitignore`), builds it with its `Dockerfile` or with [Railpack](https://railpack.com) auto-detection (Node, Python, PHP/Laravel, Go, Ruby, ...), and switches traffic only once the new version answers HTTP. A failed deploy leaves the current one serving.
- **Fail-safe deploys**: a deploy fails only because of the app (it doesn't build, crashes, or never answers HTTP). Deploys in flight when the API restarts or crashes are resumed, not failed; a container that vanishes or a node that doesn't answer is retried on a fresh placement; image copies to nodes are compressed, two at a time, and retried. Only one API runs per database (a second one refuses to start), and a tunnel left by a crashed API is cleaned up.
- **Folder links**: `tarmac link -p shop -s web` remembers which project, environment and service a folder deploys to. It's stored in `~/.config/tarmac/links.json`, not in your repo.
- **Variables at three levels**: project-wide (`--shared`), environment-wide (`--env-wide`) and per service. Later levels win, then platform variables (`PORT`, `TARMAC_PROJECT`, `TARMAC_ENVIRONMENT`, `TARMAC_SERVICE`, `TARMAC_PUBLIC_URL`, ...). Changing variables redeploys exactly the live services they affect, with no rebuild. Developers can read values in the dashboard, API and CLI; mark one **secret** (`tarmac vars set --secret KEY`, or the dashboard's Secret box) and its value is hidden everywhere once saved, though services still get it.
- **Databases, caches, queues and storage**: Postgres, MySQL, MongoDB, Valkey (Redis-compatible), RabbitMQ, and SeaweedFS (S3-compatible, one bucket per service). Adding one (dashboard, `tarmac add` or the API) puts its connection variables (`DATABASE_URL`, Laravel's `DB_*`, `MONGODB_URI`, `REDIS_*`, `AMQP_URL`, `AWS_*`/`S3_*`) in the environment as references (`DATABASE_URL=${{postgres.DATABASE_URL}}`), so every service there can use them; keys the environment already has are left alone. Builds get the PHP extensions the clients of every engine in the environment need. Live services redeploy with them once it's ready, and again when what it offers changes (its password, replicas, pooling). For a second database of a kind, reference it under other names, e.g. `REPORTS_URL=${{reports.DATABASE_URL}}`. Each start, restart, settings change, upgrade, restore or failover is recorded as one of its deployments, with a step-by-step log (its Deployments tab, or `GET .../services/{service}/operations`).
- **Variable references**: `MY_DB=${{postgres.DATABASE_URL}}` reads another service's variable, and `${{shared.KEY}}` reads a project-wide one. A reference that can't be resolved fails the deploy with the reason, and the old version keeps serving.
- **Scheduled jobs**: `tarmac service create nightly --cron "0 3 * * *" --start "php artisan app:cleanup"`, then `tarmac deploy -s nightly`. Runs use the live image and config, never overlap, and keep their output (`tarmac runs`, `tarmac run` to run now). Schedules are UTC.
- **Volumes**: `tarmac volume add /data --size 10` mounts a persistent directory from the next deploy, with a name and a size limit (`tarmac volume resize`). Usage is measured on every node inside the instance that mounts each volume (`du` over just that volume; a volume nothing runs with can't change, so keeps its reading), every two minutes for most, less often for volumes that are slow to walk (about 2% of the time spent measuring, at most 15 minutes apart), and every pass once a volume is 75% full. It's shown against the limit, which is soft: tarmac warns from 90% full, and sends a `volume.full` notification. Each environment lists its volumes, databases' included. Services with volumes stop the old deployment before starting the new one, so there are never two writers (a short outage), and restart it if the new one fails.
- **Healthcheck paths**: `tarmac config set healthcheck /up` makes an app return 2xx/3xx there before traffic switches.
- **Custom domains and HTTPS**: `tarmac domain add shop.localhost` (any `*.localhost` name works in browsers with no DNS setup; with `APPS_DOMAIN=tarmac.local`, `shop.local` works too, announced to the local network). Other names are served once you prove they're yours with a DNS TXT record (`_tarmac-challenge.<host>`; `tarmac domain verify <host>`); names under `APPS_DOMAIN` are reserved for generated domains. Every domain is also served over HTTPS with certificates from a local CA, created on first start; `tarmac ca` saves it and shows how to trust it.
- **Replicas**: `tarmac scale 3` adds or removes containers in place (new ones get traffic once healthy, removed ones finish their requests first), with round-robin load balancing at the edge, which retries another replica if one doesn't answer.
- **Rolling deploys**: with several replicas, each new one takes an old one's place in the route as it turns healthy, then the old deployment drains (in-flight requests finish, SIGTERM with 30 seconds' grace) instead of being killed.
- **Autoscaling**: `tarmac autoscale --min 1 --max 5 [--cpu 70] [--rps 50]` follows CPU (as a share of each replica's limit) and, for apps, requests per second: up within a minute, down one replica at a time after five quiet minutes. `tarmac autoscale off` stops it.
- **Scale to zero**: `tarmac config set sleep 10m` stops an app after ten minutes without requests; the next request wakes it (the edge holds it meanwhile, typically well under a second) and is served normally.
- **Prebuilt images**: `tarmac deploy --image ghcr.io/acme/web:1.4` runs a public image with no build; nodes pull it themselves. For images that listen on their own port, `tarmac config set port 80`.
- **Only the newest deploy runs**: when pushes or uploads queue up behind a deploy in progress, the older ones are skipped (shown as skipped on GitHub too) and only the latest builds.
- **Live updates**: the dashboard's deployment, service, run and environment pages stream logs and status changes as they happen (one WebSocket, `/v1/stream`), and `tarmac deploy` / `tarmac db restart` follow the same stream.
- **Log search**: `tarmac logs --search "timeout" --since 6h` searches the last 7 days of a service's output across every deployment and replica, even replaced ones; `--all` searches the whole environment and `--stream stderr` only errors. The service page has the same search box.
- **Builds** reuse cached layers (the deploy log says how many steps were reused), with dependency caches kept per project. Old images and build cache are cleaned up hourly, keeping each service's latest 5 builds for rollbacks.
- **Network logs and metrics** (in ClickHouse, kept 7 days): `tarmac requests` lists recent requests with status, duration and which replica served them; `tarmac metrics` shows CPU, memory, requests, p95 latency and 5xx per minute. The dashboard shows the same as sparkline tiles and tables.
- **Alerts**: `tarmac alert add error_rate 5 --for 5 --webhook https://hooks.slack.com/...` fires when the 5xx rate is above 5% over five minutes, records the state change and POSTs it (Slack-compatible). Metrics: `cpu`, `memory`, `error_rate`, `latency_p95`.
- **Protected environments**: `tarmac env protect production` makes every deployment there, including variable-triggered redeploys, wait for `tarmac approve <id>` (or the dashboard's Approve button), refuses deletes (services, volumes, old data) and restores until it's unprotected, and only admins copy its data or secret values elsewhere (clones, point-in-time restores).
- **Preview environments**: `tarmac preview pr-42 --from staging --ttl 48h` clones an environment that deletes itself, databases and all, when its lifetime ends.
- **Database branching**: `--data` on `tarmac env clone` and `tarmac preview` gives each cloned Postgres or MySQL database a copy of its source's data, streamed straight across before it's reported ready (admins only, like restores).
- **Promotion**: every upload's source is archived, so `tarmac promote <deployment> --to production` rebuilds exactly that code with production's config, and `tarmac rebuild` rebuilds in place (e.g. after adding a database that needs a PHP extension).
- **Database backups**: `tarmac db backup db`, `tarmac db backups db`, `tarmac db restore <backup>` (or `-e qa --into db` to restore production data into another environment), and `tarmac db backup-schedule db "0 3 * * *" --keep 7`. Postgres and MySQL; stored in the platform's object storage.
- **Engine settings**: `tarmac db settings cache` lists what an engine can do, and `tarmac db set cache maxmemory=256mb maxmemory-policy=allkeys-lru` changes it: cache eviction and persistence (Valkey), retries via delivery limits plus dead letters, TTLs and max lengths (RabbitMQ), and bucket lifecycle via `object_ttl` (S3).
- **Point-in-time restore**: `tarmac db pitr db on` archives a Postgres database's log continuously; `tarmac db restore db --to-time "2026-11-04 08:39:09"` makes a new database with its data as it was then (any moment of the last week, to within a minute), leaving the original running.
- **Multiple hosts**: list nodes in `var/nodes.json` (Docker hosts reached over SSH; see `deploy/nodes.example.json`) and environments in their cluster spread replicas across them, keep databases with their data, and reach each other over Swarm overlay networks. `tarmac nodes` shows them; `tarmac env create staging --cluster mini` picks where an environment runs. Built images reach nodes through the registry when `relay.registry` is set: a node fetches only the layers it lacks (usually just the app's own), so a redeploy's image arrives in under a second instead of ~50 s for a whole-image copy, which is the fallback. Each hour the registry drops images no deployment needs (the same ones pruned from the nodes: all but the live, in-flight and last five per service) and frees their layers; its compose service has `REGISTRY_STORAGE_DELETE_ENABLED` for that. When the nodes are Colima VMs on one Mac, `scripts/mini-nodes.sh` keeps them able to come back after a restart: it pins each VM's swarm address (Colima reshuffles the VMs' shared-network addresses on every boot, and macOS keeps them from reaching each other on vmnet), makes or mends the swarm on those addresses, and installs a launch agent that starts the VMs at login (turn on automatic login there to survive a power cut).
- **Isolation between workspaces**: each environment builds in its own BuildKit builder, stores point-in-time archives in its own bucket (each database with a storage account reaching only its own archive), and its containers can't reach the platform's services or other workspaces' ports. The master key lives in a KMS (OpenBao).
- **Encryption at rest**: variables, database credentials, deployment snapshots, webhook URLs, backups and source archives are encrypted with a key per workspace, wrapped by a master key in `var/keys/master.key` (back it up; rotate by adding a new key first).
- **Read replicas**: `tarmac db replicas db 2` adds Postgres hot standbys at `db-replica`, and services can reference `DATABASE_READ_URL` and `DB_READ_HOST`.
- **Connection pooling**: `tarmac db set db pooling=on` runs PgBouncer at `db-pooler` (`pool_mode` transaction or session, `pool_size`), and services can reference `DATABASE_POOL_URL` and `DB_POOL_HOST`; `DATABASE_URL` stays direct, for migrations. Prepared statements work in transaction mode.
- **Accounts and workspaces**: `tarmac signup`, `tarmac login`, `tarmac workspace create|use`, `tarmac members invite <email> --role developer` (emails a one-time link, also printed; `tarmac join <link>`), `tarmac password forgot` / `tarmac password reset <link>`, `tarmac members role <email> admin`, and `tarmac tokens` for CI. The dashboard has the same: sign-in, a workspace switcher, and a workspace page with members, invitations, tokens, activity and usage.
- **GitHub**: connect the GitHub App on the workspace page, then `tarmac github link owner/repo -s web --previews` deploys the branch now and on every push, with commit statuses, and gives each pull request a `pr-<n>` preview environment, listed in a comment on the PR. `--dir apps/web` builds a monorepo's subdirectory, `--wait-for-ci` deploys only after the commit's checks pass, `[skip deploy]` in a commit message skips it, and `tarmac github deploy v1.2.0` deploys any branch, tag or commit. Deploys show up as GitHub deployments with a "View deployment" link. Sign in with GitHub on the dashboard, or `tarmac login --github` in the terminal. Connecting an installation takes the GitHub account it's on, or an owner of the organization (the app needs the organization permission Members: read-only to check); connecting it to another workspace moves it there, once they confirm on the dashboard. Installations connected before that check can only deploy public repositories until such an admin confirms them from the workspace page. Previews of a protected environment get its variables except the secret ones (older previews lose their copies at the next start-up), and their deploys wait for approval.
- **Notifications**: `tarmac notify add https://hooks.slack.com/services/... --events deploy.failed,alert.firing -p shop` sends a workspace's events to Slack, or to any URL as signed JSON: deploys, approvals, alerts, failed job runs and backups. `tarmac notify` shows recent deliveries; `tarmac notify test <name>` sends one now.
- **API description**: [docs/openapi.json](docs/openapi.json) (also at `GET /v1/openapi.json`) is an OpenAPI 3.1 document of every endpoint, generated from the router, with the core resources' bodies; feed it to an SDK generator. CI fails if it's out of date.
- **Audit log**: `tarmac audit` shows every change, and every refused one, by whom, via the CLI, dashboard or API, with the result.
- **Usage**: `tarmac usage` reports CPU core-hours, memory GB-hours, egress, requests and backup storage per service, the basis for billing (phase 4d).
- **Console**: `tarmac shell` opens an interactive shell in the live container (`--replica n`, or `-- <command>` for one command; databases have no shell, `tarmac db connect` reaches them), and the dashboard has a run-a-command console.
- **Workers**: same codebase, different start command, e.g. `php artisan queue:work`.
- **Environment management**: create (`tarmac env create qa`), clone (`tarmac env clone production qa` copies services and variables, with fresh, empty databases), rename (`tarmac env rename qa test`, which moves the URLs live without restarting anything), change the default (`tarmac env default test`), and delete. A project always keeps at least one environment; deleting the default promotes the oldest remaining one.
- **Pre-deploy commands** (e.g. migrations) run in a one-off container before traffic switches, with the service's CPU and memory limits and a time limit (`PRE_DEPLOY_TIMEOUT`, default 30m).
- **Dashboard** at http://tarmac.localhost:8080 does what the CLI does, so you can sign in and deploy without it: create and delete projects; create, clone, rename, protect and delete environments (with preview lifetimes); create apps, workers, scheduled jobs and databases; deploy from GitHub, a public Git URL or a prebuilt image (folders go through the CLI); edit variables at every level (paste a .env file); change start and pre-deploy commands, healthchecks, schedules and replicas; add volumes, domains and alerts; edit engine settings, read replicas and backup schedules; restore backups. Plus deployments with cancel, redeploy and rollback, build and runtime logs, and configuration snapshots.
- Apps keep serving if the API is down, and the API reconciles routes when it restarts.

**Your app's one requirement:** listen for HTTP on the port in the `PORT` environment variable (apps only).

**Laravel** works with no setup beyond an `APP_KEY`: add Postgres or MySQL, deploy, and Railpack's start script runs the migrations.

## Walkthrough

```bash
cd ~/code/shop                                  # a Laravel app
tarmac link -p shop -s web                         # creates the project
tarmac vars set --shared APP_ENV=production LOG_CHANNEL=stderr
tarmac vars set --shared APP_KEY                  # secrets: a hidden prompt (or stdin, or --file .env), not the arguments
tarmac db create postgres                          # provisions; DB_* etc. go in the environment
tarmac db create valkey cache                      # REDIS_*
tarmac deploy                                      # → http://web-shop.localhost

tarmac add seaweedfs media                        # S3 bucket: AWS_BUCKET, AWS_ENDPOINT, ...
tarmac config set healthcheck /up                  # Laravel's health route

tarmac service create scheduler --cron "* * * * *" --start "php artisan schedule:run"
tarmac deploy -s scheduler                         # Laravel's scheduler, every minute (UTC)
tarmac run -s scheduler                            # run it now, follow the output

tarmac domain add shop.localhost                   # → http(s)://shop.localhost
tarmac scale 3                                     # three replicas behind the edge
tarmac alert add latency_p95 500 --for 5           # p95 above 500 ms for 5 minutes
tarmac shell -- php artisan about                  # or just `tarmac shell` for a terminal

tarmac db backup-schedule postgres "0 3 * * *"     # nightly backups, keep 7
tarmac db replicas postgres 2                      # read replicas → DB_READ_HOST
tarmac db set cache maxmemory=256mb maxmemory-policy=allkeys-lru
tarmac env protect production                      # deploys now wait for `tarmac approve`
tarmac preview pr-42 --from staging --ttl 48h      # a throwaway copy of staging
tarmac promote <staging-deployment> --to production   # same source, production's config

tarmac service create worker --worker --start "php artisan queue:work"
tarmac deploy -s worker                            # same code, runs as a worker

tarmac env clone production staging               # web, worker, postgres, cache
tarmac deploy -e staging                           # → http://web-shop-staging.localhost
tarmac deploy -e staging -s worker

tarmac env rename staging qa                       # → http://web-shop-qa.localhost
tarmac env default qa                              # qa gets web-shop.localhost
tarmac env                                         # list, ★ marks the default

tarmac deployments                                 # history for web in the default env
tarmac rollback <deployment>                       # old image + its exact variables
tarmac cancel <deployment>                         # stop a build in progress
tarmac redeploy                                    # live image, current config
tarmac services -e production
tarmac vars -e production                          # every variable web gets there, with sources
```

`tarmac help` lists everything. Every command takes `-p/--project`, `-e/--env` and `-s/--service`. Without them it uses the folder's link, then the folder's name, the project's default environment, and the folder's name. `tarmac project create shop --env main` starts a project with an environment named `main`.

## Not built yet

See [docs/roadmap.md](docs/roadmap.md). Next up: billing through Stripe (phase 4d). Point-in-time restore for Postgres is deferred to phase 5, with Firecracker and multi-host.

## Run it

Needs macOS on Apple Silicon (M3+ for the Firecracker experiments; everything else works on any M-series chip).

```bash
just bootstrap   # brew bundle, Railpack, .env
just vm-up       # Linux VM (Colima) that runs Docker and the apps
just up          # Postgres, NATS, ClickHouse, Valkey, registry, S3
just dev         # API + dashboard on :8080, edge router on :80
```

The dashboard is at http://tarmac.localhost:8080 (`DASHBOARD_URL`), a host of its own: cookies ignore ports, so on `localhost` its sign-in cookie would also go to every app published on a localhost port. Opening http://localhost:8080 in a browser takes you there (removing the cookies that came to localhost, which sign nobody in there). Apps published on 127.0.0.1 still get cookies sent to `tarmac.localhost`, so a session only counts on the scheme and host it was made on, and only this machine reaches the plain-HTTP one; `TARMAC_PUBLISH_IP=127.0.0.2` keeps apps' ports off that address altogether (see `.env.example`). On a real domain, serve apps under one of their own (`APPS_DOMAIN`): apps under `DASHBOARD_URL`'s registrable domain could set cookies it gets, so the API refuses to start that way.

To open the dashboard from your phone or another computer on the same network, set `DASHBOARD_HOSTS=tarmac.local` in `.env`. The edge router then announces `tarmac.local` over Bonjour (macOS `dns-sd`) and serves the dashboard at https://tarmac.local (plain HTTP is redirected, and browsers are told to stick to HTTPS there; bookmark the https:// address, and treat a plain http://tarmac.local page asking for your password as an impostor), while the API itself still listens on loopback only. The edge proves itself to the API with `EDGE_SECRET`; without it the dashboard isn't served there. Bonjour names can be announced by anyone on the network, so trust the local CA on each device and heed certificate warnings: copy `var/edge-ca/ca.crt` to it yourself (AirDrop, a cable; not over the network you're protecting), compare `openssl x509 -noout -fingerprint -sha256 -in var/edge-ca/ca.crt` with what the device shows, then on iOS install the profile (Settings, General, VPN & Device Management) and turn it on under Settings, General, About, Certificate Trust Settings; on macOS add it to the System keychain and set it to Always Trust; on Android install it under Security, Encryption & credentials. Keep `var/edge-ca/ca.key` private: it can sign a certificate for any site those devices trust. iPhones, iPads and Macs resolve `.local` names; Android's support varies by app and version. GitHub sign-in and connecting GitHub return to the address they started at, so add `https://tarmac.local/github/callback` to the GitHub App's callback URLs (after the `DASHBOARD_URL` one, which installs return to). https://tarmac.localhost is sent to `DASHBOARD_URL` unless that is the https one.

To open apps from those devices too, put them under that name: `APPS_DOMAIN=tarmac.local` and `APP_URL_FORMAT=https://%s.tarmac.local`. Bonjour has no wildcards, so the edge announces each app's name (and each custom `.local` domain) as its route appears, withdraws it when it goes, and announces them all again when the machine's address changes. That's safe next to the dashboard because `tarmac.local` is served over HTTPS only, where its cookies are `__Host-` ones apps under it can't set, and the API refuses requests from other origins that change things.

Add `.tools/bin` to your `PATH` to run `tarmac` from any folder:

```bash
export PATH="$HOME/Developer/ideas/tarmac/.tools/bin:$PATH"
```

Try the examples ([examples/](examples/README.md): twenty small working apps across every runtime tarmac builds, using its databases, queues, buckets and volumes): `tarmac deploy examples/marketing-site` needs nothing else; `examples/shop` wants Postgres and Valkey (`tarmac add postgres -p shop`, `tarmac add valkey -p shop`); `examples/file-drop` a volume (`tarmac volume add /data -p file-drop`, then `tarmac redeploy -p file-drop`). Each app's README lists what it reads.

### Demo data

With the platform running (`just dev`), `just seed` fills it with demo data:

- **Accounts** `uxtest@tarmac.test` (a platform operator; its existing password and authenticator from `var/ux-test-account.env` are kept), `alice@tarmac.test` and `bob@tarmac.test`, each with a confirmed email, a password, an authenticator app and recovery codes, all written to `var/seed-accounts.env` (0600). Sign in with the password, then a code from the TOTP secret (`oathtool --totp -b <secret>`, or add the secret to an authenticator app).
- **Workspaces** Acme (uxtest owner, alice developer), Globex (alice owner, uxtest admin) and Initech (bob owner, uxtest viewer, alice developer), with projects like `storefront`, `billing`, `analytics`, `marketing-site`, `platform` and `tps-reports`: every engine (Postgres with a read replica and pooling, MySQL, MongoDB, Valkey, Redis, RabbitMQ, SeaweedFS) and every example app, wired into working flows (a shop whose orders a worker fulfils; invoices paid through a queue; analytics collected, rolled up and charted; a status page watching the platform's services over the private network), `${{db.DATABASE_URL}}`-style references at environment and service level, shared and secret variables, a volume, a custom domain (https://acme-shop.local), an alert, a Slack notification channel, a staging and a preview environment, and a protected one.

It's sized for the dev VM: apps get 0.25 vCPU / 256 MB and sleep after ten idle minutes, engines the dev preset, and two builds run at a time. It waits a few minutes at most for each engine and deploy, reports what failed without stopping, and ends with every service's status and URL. Running it again keeps what exists (by name), retries what failed (restarting engines that failed), fills in what's missing, and removes apps the plan no longer has; `-redeploy` deploys every app again from its example. A protected environment's protection is lifted for the run and put back at the end. The accounts are made straight in the database (it needs `DATABASE_URL` and the encryption keys the API uses); everything else goes through the API (`TARMAC_API_URL`) with a short-lived token per account, deleted at the end. Flags: `just seed -builds 2 -deploy-wait 8m -engine-wait 4m -redeploy`.

## Testing

`go test ./...` in each module runs the unit tests (CI runs them, with `gofmt` and `go vet`, on every push).

`just e2e` runs the end-to-end suite against the running platform (`just dev`), in about 8 minutes, in a project of its own that it deletes afterwards. It deploys an image and an example app from source, provisions every engine, backs up, restores and rotates passwords, fills a volume until `volume.full` fires (its webhook is on this machine, so that check needs `WEBHOOK_ALLOW_PRIVATE=true` in `.env`; without it, it is skipped), scales through the edge router, and samples this machine's process list for any secret it set (with a canary, so the check can't pass by seeing nothing). `E2E_ONLY=deploy,source,databases,volumes,scaling` runs some parts; `E2E_KEEP=1` keeps the project. Run it before and after changes to how services run. Details in [e2e/doc.go](e2e/doc.go).

## How it works

```
tarmac deploy ──tar.gz──► API (:8080) ── project/env/service/deployment in Postgres (versioned migrations)
                         │
                         ├─ config:  resolve variables (project → env → service → platform, references resolved), snapshot them
                         ├─ build:   Dockerfile → docker build
                         │           otherwise  → railpack prepare → BuildKit (variables as secrets + secrets-hash)
                         ├─ run:     the runtime (Docker today) starts it on the environment's network, under the service's name
                         ├─ check:   apps answer HTTP; workers stay up
                         └─ route:   NATS KV "routes": domain → 127.0.0.1:<port>   (apps only)
                                          │ (watched)
browser ── http://web-shop.localhost ─► edge router (:80) ──► web's live container
```

| Code | What it is |
|---|---|
| [services/api](services/api) | Control-plane API, deploy pipeline, dashboard |
| [services/api/migrations](services/api/migrations) | SQL migrations, applied in order on start |
| [services/api/engines](services/api/engines) | Database and cache types: one file each |
| [services/api/runtime.go](services/api/runtime.go) | The runtime: how instances, volumes, networks and images are run (Docker today; Firecracker next) |
| [services/api/internal/dockerapi](services/api/internal/dockerapi) | A Docker Engine API client over a node's socket, which the Docker runtime uses ([engineapi.go](services/api/engineapi.go) keeps one per node) |
| [docs/code-style.md](docs/code-style.md) | How the Go code is organised and commented: file and function sizes, comment structure, design principles |
| [services/edge](services/edge) | Edge router: domain → live container |
| [cli](cli) | `tarmac` CLI |
| [examples](examples) | Sample apps |
| [docs/roadmap.md](docs/roadmap.md) | Phases |

Build workspaces and deploy logs are kept in `var/` (gitignored).

### Runtimes

Everything that starts, stops, inspects or reaches into what tarmac runs (apps', workers' and jobs' replicas, databases and their helpers), and their volumes, networks and images, goes through the `Runtime` interface in [runtime.go](services/api/runtime.go). Instances are described by an `InstanceSpec` (image, command, variables, mounts, network aliases, a published port, limits, labels), not by Docker flags, so another way of running them (Firecracker microVMs, roadmap phase 5d) is a second implementation. Builds stay outside it: they make OCI images, which any runtime starts from.

The Docker runtime talks to each node's Docker over the Engine API ([internal/dockerapi](services/api/internal/dockerapi), with one client per node in [engineapi.go](services/api/engineapi.go); the calls in the `runtime_*.go` files), keeping a connection pool per node's socket, rather than starting a `docker` process per call. A call costs a few milliseconds instead of ~30; followed logs are streams inside the API, not a process per container; and a command's secrets travel in the request, so no process's arguments or environment hold them. Pulls, image transfers and the streams callers wire up themselves (terminals, backups, restores) still use the docker CLI. A request whose link to a node drops is retried once the node answers again, as CLI commands are.

`just e2e` checks a runtime end to end.

### Adding a database, cache, queue or storage engine

Write one file in [services/api/engines](services/api/engines) that implements `Engine`: its category, image and versions, how credentials are generated, its ready check, and the variables it offers for reference. Then register it in `init`. Provisioning, private networking, variable references, environment cloning, the API, CLI and dashboard are shared and don't change. Engines can also implement optional interfaces for more: `BuildHinter` (build-time extras, like PHP's `pdo_pgsql`), `Initializer` (setup once ready, like creating a bucket), `Backuper` (backups and restore), `Configurable` (settings), and `Replicable` (read replicas).

### Things to know

- Railpack builds get the service's variables (as BuildKit secrets, like Railway), because frameworks like Laravel cache config at build time. A `secrets-hash` build argument stops one environment's cached config from being reused in another's build. The catch: such a cache can end up in the image.
- Variable values, database credentials and configuration snapshots aren't encrypted at rest yet.
- The API requires a session or API token for everything but health checks and sign-in, and both are only made once a second factor is presented. It still listens on 127.0.0.1 only, answers only requests addressed to localhost (blocking DNS rebinding), and refuses cross-site writes (blocking CSRF), because it serves plain HTTP; the edge router (:80, :443) is the only part reachable from the network. Session cookies are HttpOnly and SameSite=Lax.
- Rolling back restores a deployment's image and configuration, not the service's settings. The next deploy uses the current variables again.
- Docker networks, containers and volumes are named by ID, so renaming an environment never touches what's running. After a rename, running apps keep their old `TARMAC_ENVIRONMENT` and `TARMAC_PUBLIC_URL` until their next deploy.

## Local services

| Service | Port(s) | Notes |
|---|---|---|
| Dashboard / API | 127.0.0.1:8080 | dashboard at `tarmac.localhost:8080` (its own host, so apps on localhost ports never get its cookies); loopback only (plain HTTP) |
| Edge router | 80, 443 | serves `*.localhost` and custom domains; HTTPS via the local CA in `var/edge-ca` |
| Postgres 18 | 5432 | platform database; user `tarmac`, `POSTGRES_PASSWORD`; `just psql` |
| NATS (JetStream) | 4222 | holds the routes bucket; user `tarmac`, `NATS_PASSWORD`; monitoring (8222) inside its container only |
| ClickHouse | 8123, 9000 | user `tarmac`, `CLICKHOUSE_PASSWORD`; network logs and metrics |
| Valkey | 6379 | `VALKEY_PASSWORD` |
| OCI registry | 5050 | token auth, tokens from the API (see Registry tokens); 5000 is taken by macOS AirPlay |
| SeaweedFS S3 | 8333, 9333 | 4.48 or later (pinned); holds source archives (`tarmac-sources`), backups (`tarmac-backups`) and each workspace's bucket |
| Mailpit | SMTP 1025, web 8025 | catches all email (invitations, password resets): http://localhost:8025 |
| OpenBao (KMS) | 8200 | holds the master key; the platform initializes and unseals it (`var/kms/`, back it up) |
| Image mirrors | 5051 (ghcr.io), 5052 (Docker Hub) | pull-through caches for the workspace builders, which reach them from their own network (`tarmac-builds`) |

### Service passwords

Postgres, NATS, ClickHouse and Valkey each have a password of their own in `.env`, generated by `scripts/env-keys.sh` (part of `just bootstrap`). `compose.yaml` gives them to the services, and `DATABASE_URL`, `NATS_URL`, `CLICKHOUSE_URL` and `VALKEY_URL` carry them to the API and the edge router, which refuse to start without them (`PLATFORM_ALLOW_INSECURE=true` allows it, for development only). The API runs its docker CLI with a config of its own, made from `DOCKER_CONFIG`: `var/docker`, without any registry credentials. Registry credentials in `DOCKER_CONFIG` (for private base images, or a Docker Hub login) reach no docker command the platform runs, builds above all: pulls outside the builders' mirrors, such as an app deployed from a public image, are anonymous, within Docker Hub's anonymous rate limit.

### Registry tokens

The registry runs with token auth. Builds are named per workspace, `tarmac/<workspace>/<service>:<deployment>`, and the API signs a short-lived token (ES256, minutes) for each push, pull and clean-up request, naming only the repositories that request needs: a transfer to a node pushes with a push token for the image's one repository and hands the node's Docker a pull-only token for it in that pull's `X-Registry-Auth`, so no node or docker config holds a registry credential, and a leaked token reaches one repository of one workspace for minutes. The registry's clean-up uses a GC scope only the API mints (list, read and delete, never push). The platform's own shared images (the database engines' archiver images, an explicit list) move with a platform scope that reaches no workspace's namespace. The signing key is `var/registry-key/token.key` (0600, made at first start); the registry trusts its certificate, `var/registry-certs/token.crt`. No token endpoint is served: only the API mints tokens, and the realm the registry names is a placeholder. A transfer the registry refuses a token for fails rather than copying the image whole, and `/healthz` reports `registry tokens` failing (after the certificate is made again, restart the registry with `just up`). `just up` makes the key and certificate before starting the registry.

To change a password, edit it in `.env` (and in its URL), run `just db-password` for Postgres (it keeps the password it was made with), then `just up`.

The justfile sets `DOCKER_CONFIG=./.docker` and `DOCKER_HOST` to the Colima socket, so recipes don't depend on (or change) `~/.docker`. To use the plain `docker` CLI outside `just`:

```bash
export DOCKER_CONFIG=$PWD/.docker DOCKER_HOST=unix://$HOME/.colima/tarmac/docker.sock
```

## Firecracker (future app runtime)

`just fc-setup` installs Firecracker in the VM, and `just fc-smoke` boots a microVM to its login prompt. Apps move from containers to microVMs in phase 5.

## Everyday commands

`just dev` / `just up` / `just down` / `just reset` (wipes data) / `just logs [svc]` / `just ps` / `just vm-ssh` / `just vm-down`
