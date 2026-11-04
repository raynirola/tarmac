#!/usr/bin/env bash
# Boots a throwaway Firecracker microVM and waits for the guest login prompt.
# Run as root inside the Colima VM: `just fc-smoke`.
set -euo pipefail

DIR=/var/lib/neocloud/firecracker
[[ -f "$DIR/vmlinux" && -f "$DIR/rootfs.ext4" ]] || { echo "run 'just fc-setup' first" >&2; exit 1; }

work="$(mktemp -d)"
trap 'kill "$pid" 2>/dev/null || true; rm -rf "$work"' EXIT
cp --sparse=always "$DIR/rootfs.ext4" "$work/rootfs.ext4"

cat >"$work/vm.json" <<EOF
{
  "boot-source": {
    "kernel_image_path": "$DIR/vmlinux",
    "boot_args": "console=ttyS0 reboot=k panic=1 pci=off"
  },
  "drives": [
    { "drive_id": "rootfs", "path_on_host": "$work/rootfs.ext4", "is_root_device": true, "is_read_only": false }
  ],
  "machine-config": { "vcpu_count": 1, "mem_size_mib": 256 }
}
EOF

start=$(date +%s%N)
firecracker --no-api --config-file "$work/vm.json" >"$work/console.log" 2>&1 &
pid=$!

for _ in $(seq 1 300); do
  if grep -q "login:" "$work/console.log"; then
    echo "microVM booted to login prompt in $(( ($(date +%s%N) - start) / 1000000 )) ms"
    exit 0
  fi
  kill -0 "$pid" 2>/dev/null || break
  sleep 0.1
done

echo "microVM did not reach a login prompt; console output:" >&2
tail -40 "$work/console.log" >&2
exit 1
