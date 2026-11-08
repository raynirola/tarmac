set dotenv-load

vm := "tarmac"

# Project-scoped Docker CLI config, talking straight to the Colima VM's daemon.
export DOCKER_CONFIG := justfile_directory() / ".docker"
export DOCKER_HOST := "unix://" + home_directory() / ".colima" / vm / "docker.sock"

default:
    @just --list

# Install host tools and create .env, with generated keys and service passwords
bootstrap:
    brew bundle
    bash scripts/install-railpack.sh
    test -f .env || cp .env.example .env
    bash scripts/env-keys.sh .env

# Run the platform: control-plane API + dashboard (:8080) and edge router (:80).
# DASHBOARD_HOSTS=tarmac.local also serves the dashboard at https://tarmac.local to
# every device on the local network (phones too), announced over Bonjour.
dev: cli
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'kill 0' EXIT
    go build -o .tools/bin/tarmac-api ./services/api
    go build -o .tools/bin/tarmac-edge ./services/edge
    just announce &
    .tools/bin/tarmac-edge & .tools/bin/tarmac-api & wait

# Announce each .local name in DASHBOARD_HOSTS over Bonjour (mDNS), pointing at this
# Mac's address on the local network, until stopped; re-announces when that changes.
announce:
    #!/usr/bin/env bash
    set -uo pipefail
    names=$(tr ',' '\n' <<<"${DASHBOARD_HOSTS:-}" | tr -d ' ' | grep -iE '\.local\.?$' || true)
    [ -n "$names" ] || exit 0
    command -v dns-sd >/dev/null || { echo "announce: dns-sd not found (macOS only); skipping"; exit 0; }
    pids=(); ip=""
    trap 'kill "${pids[@]}" 2>/dev/null' EXIT
    while :; do
      iface=$(route -n get default 2>/dev/null | awk '/interface:/{print $2}')
      now=$(ipconfig getifaddr "${iface:-en0}" 2>/dev/null || true)
      if [ "$now" != "$ip" ]; then
        [ ${#pids[@]} -gt 0 ] && kill "${pids[@]}" 2>/dev/null; pids=(); ip=$now
        if [ -n "$ip" ]; then
          for host in $names; do
            host=${host%.}
            dns-sd -P "${host%.local}" _https._tcp local 443 "$host" "$ip" path=/ >/dev/null & pids+=($!)
            echo "announce: https://$host -> $ip"
          done
        else
          echo "announce: not on a network; waiting"
        fi
      fi
      sleep 15
    done

# End-to-end suite against the running platform (just dev): deploys, every engine,
# backups, volumes, scaling, secrets. Makes and deletes its own project. E2E_ONLY=deploy,...
e2e *args:
    cd e2e && go test -tags e2e -count=1 -timeout 40m -v {{args}} ./...

# Fill the running platform (just dev) with demo data: three accounts (credentials in
# var/seed-accounts.env), workspaces with different roles, every engine and an app per
# example runtime. Safe to run again. Flags: -builds 2 -deploy-wait 8m -engine-wait 4m
seed *args:
    go run ./services/api seed {{args}}

# Build the tarmac CLI into .tools/bin (add it to PATH to run `tarmac` anywhere)
cli:
    go build -o .tools/bin/tarmac ./cli

# Start the Linux dev VM (Colima, Apple Virtualization, nested KVM for Firecracker)
vm-up:
    colima start {{vm}} --vm-type vz --nested-virtualization --mount-type virtiofs --cpu 6 --memory 12 --disk 60

vm-down:
    colima stop {{vm}}

vm-ssh *args:
    colima ssh -p {{vm}} -- {{args}}

# Start backing services (Postgres, NATS, ClickHouse, Valkey, registry, S3). First makes
# the registry's token signing key and certificate if they're missing (the registry
# trusts the certificate), restarting the registry when the certificate is new.
up:
    #!/usr/bin/env bash
    set -euo pipefail
    made=$(go run ./services/api registry-key)
    [ -z "$made" ] || echo "$made"
    docker compose up -d --wait
    [ -z "$made" ] || docker compose restart registry

down:
    docker compose down

# Wipe all service data
reset:
    docker compose down -v

logs *svc:
    docker compose logs -f {{svc}}

ps:
    docker compose ps

psql:
    psql "$DATABASE_URL"

# Give the platform database POSTGRES_PASSWORD after changing it in .env (it keeps the one it was made with)
db-password:
    docker compose up -d --wait postgres
    echo "ALTER USER tarmac PASSWORD :'pw'" | docker compose exec -T postgres psql -q -U tarmac -d tarmac -v pw="$POSTGRES_PASSWORD"

# Make an account a platform operator (it can see and manage the nodes)
operator email:
    echo "UPDATE users SET operator = true WHERE email = lower(:'email')" | psql "$DATABASE_URL" -v email='{{email}}'

# Mark an account's email as confirmed, for installs that can't send mail (SMTP_ADDR=off).
# They then accept their invitations from the invitation links.
verify-email email:
    echo "UPDATE users SET email_verified = true WHERE email = lower(:'email')" | psql "$DATABASE_URL" -v email='{{email}}'

# Let an account create workspaces of its own when signups are by invitation only
# (TARMAC_SIGNUP=invite); invited accounts otherwise can't
allow-workspaces email:
    echo "UPDATE users SET creates_workspaces = true WHERE email = lower(:'email')" | psql "$DATABASE_URL" -v email='{{email}}'

# Run only the control-plane API
api:
    go run ./services/api

# Run only the edge router
edge:
    go run ./services/edge

# Run the tarmac CLI, e.g. `just tarmac deploy examples/node-hello`
tarmac *args:
    go run ./cli {{args}}

# Install Firecracker + a test kernel/rootfs inside the dev VM
fc-setup:
    colima ssh -p {{vm}} -- sudo bash "{{justfile_directory()}}/scripts/firecracker-setup.sh"

# Boot a throwaway microVM inside the dev VM and wait for its login prompt
fc-smoke:
    colima ssh -p {{vm}} -- sudo bash "{{justfile_directory()}}/scripts/firecracker-smoke.sh"
