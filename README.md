# neocloud

Developer PaaS (Railway / Fly.io / Laravel Cloud style). Design: [../neocloud-paas-system-design.md](../neocloud-paas-system-design.md).

## Local environment

```
macOS (Apple Silicon M3+)
├── go run ./services/api        control-plane API      :8080
├── go run ./cli                 neo CLI
└── Colima VM "neo" (Ubuntu, Apple Virtualization, nested KVM)
    ├── Docker: compose.yaml backing services (ports forwarded to the Mac)
    └── Firecracker microVMs (the app runtime), via /dev/kvm
```

Nested virtualization needs an M3 or newer chip and macOS 15+. On older Macs, everything except the Firecracker recipes still works.

### First run

```bash
just bootstrap   # brew bundle + .env
just vm-up       # Colima VM: 6 CPU, 12 GB RAM, 60 GB disk
just up          # backing services, waits for health checks
just fc-setup    # Firecracker + test kernel/rootfs inside the VM
just fc-smoke    # boot a microVM to its login prompt
just api         # in another terminal
just neo status  # → 200 OK {"nats":"ok","postgres":"ok","temporal":"ok"}
```

### Services

| Service | Port(s) | Notes |
|---|---|---|
| Postgres 18 | 5432 | `neo` / `neo`, db `neo` — `just psql` |
| NATS (JetStream) | 4222, monitor 8222 | |
| Temporal dev server | 7233, UI http://localhost:8233 | |
| ClickHouse | 8123 (HTTP), 9000 (native) | `neo` / `neo` |
| Valkey | 6379 | |
| OCI registry | 5050 | 5000 is taken by macOS AirPlay |
| SeaweedFS S3 | 8333 (S3), 9333 (master) | no auth locally |

### Docker config

The justfile sets `DOCKER_CONFIG=./.docker` and `DOCKER_HOST` to the Colima socket, so `just` recipes don't depend on (or change) `~/.docker`. To use the plain `docker` CLI outside `just`:

```bash
export DOCKER_CONFIG=$PWD/.docker DOCKER_HOST=unix://$HOME/.colima/neo/docker.sock
```

### Firecracker notes

- Artifacts live in the VM at `/var/lib/neocloud/firecracker` (`vmlinux`, `rootfs.ext4`).
- Kernel and rootfs come from Firecracker's CI bucket, which lags releases. `fc-setup` walks back to the newest CI version that has them (e.g. Firecracker v1.17 with v1.15 CI artifacts).
- `fc-smoke` boots a full Ubuntu userspace in about 10 s under nested virtualization. Production cold starts will come from minimal rootfs images and memory snapshots, not this.

### Everyday commands

`just up` / `just down` / `just reset` (wipes data) / `just logs [svc]` / `just ps` / `just vm-ssh` / `just vm-down`
