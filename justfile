set dotenv-load

vm := "tarmac"

# Project-scoped Docker CLI config, talking straight to the Colima VM's daemon.
export DOCKER_CONFIG := justfile_directory() / ".docker"
export DOCKER_HOST := "unix://" + home_directory() / ".colima" / vm / "docker.sock"

default:
    @just --list

# Install host tools and create .env
bootstrap:
    brew bundle
    bash scripts/install-railpack.sh
    test -f .env || cp .env.example .env

# Run the platform: control-plane API + dashboard (:8080) and edge router (:80)
dev: cli
    #!/usr/bin/env bash
    set -euo pipefail
    trap 'kill 0' EXIT
    go build -o .tools/bin/tarmac-api ./services/api
    go build -o .tools/bin/tarmac-edge ./services/edge
    .tools/bin/tarmac-edge & .tools/bin/tarmac-api & wait

# End-to-end suite against the running platform (just dev): deploys, every engine,
# backups, volumes, scaling, secrets. Makes and deletes its own project. E2E_ONLY=deploy,...
e2e *args:
    cd e2e && go test -tags e2e -count=1 -timeout 40m -v {{args}} ./...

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

# Start backing services (Postgres, NATS, ClickHouse, Valkey, registry, S3)
up:
    docker compose up -d --wait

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

# Make an account a platform operator (it can see and manage the nodes)
operator email:
    echo "UPDATE users SET operator = true WHERE email = lower(:'email')" | psql "$DATABASE_URL" -v email='{{email}}'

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
