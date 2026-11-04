set dotenv-load

vm := "neo"

# Project-scoped Docker CLI config, talking straight to the Colima VM's daemon.
export DOCKER_CONFIG := justfile_directory() / ".docker"
export DOCKER_HOST := "unix://" + home_directory() / ".colima" / vm / "docker.sock"

default:
    @just --list

# Install host tools and create .env
bootstrap:
    brew bundle
    test -f .env || cp .env.example .env

# Start the Linux dev VM (Colima, Apple Virtualization, nested KVM for Firecracker)
vm-up:
    colima start {{vm}} --vm-type vz --nested-virtualization --mount-type virtiofs --cpu 6 --memory 12 --disk 60

vm-down:
    colima stop {{vm}}

vm-ssh *args:
    colima ssh -p {{vm}} -- {{args}}

# Start backing services (Postgres, NATS, Temporal, ClickHouse, Valkey, registry, S3)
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

# Run the control-plane API on the Mac
api:
    go run ./services/api

# Build and run the neo CLI
neo *args:
    go run ./cli {{args}}

# Install Firecracker + a test kernel/rootfs inside the dev VM
fc-setup:
    colima ssh -p {{vm}} -- sudo bash "{{justfile_directory()}}/scripts/firecracker-setup.sh"

# Boot a throwaway microVM inside the dev VM and wait for its login prompt
fc-smoke:
    colima ssh -p {{vm}} -- sudo bash "{{justfile_directory()}}/scripts/firecracker-smoke.sh"
