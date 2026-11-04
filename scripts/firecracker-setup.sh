#!/usr/bin/env bash
# Installs Firecracker plus a CI kernel and Ubuntu rootfs inside the dev VM.
# Run as root inside the Colima VM: `just fc-setup`.
set -euo pipefail

ARCH="$(uname -m)"
DIR=/var/lib/neocloud/firecracker
RELEASES=https://github.com/firecracker-microvm/firecracker/releases
CI_BUCKET=https://s3.amazonaws.com/spec.ccfc.min

if [[ ! -e /dev/kvm ]]; then
  echo "error: /dev/kvm missing. Start the VM with --nested-virtualization (needs Apple M3+ and macOS 15+)." >&2
  exit 1
fi

export DEBIAN_FRONTEND=noninteractive
command -v unsquashfs >/dev/null || { apt-get update -qq && apt-get install -y -qq squashfs-tools e2fsprogs curl; }

mkdir -p "$DIR"
cd "$DIR"

if ! command -v firecracker >/dev/null; then
  version="$(basename "$(curl -fsSLI -o /dev/null -w '%{url_effective}' "$RELEASES/latest")")"
  echo "installing firecracker $version"
  curl -fsSL "$RELEASES/download/$version/firecracker-$version-$ARCH.tgz" | tar -xz
  install -m 0755 "release-$version-$ARCH/firecracker-$version-$ARCH" /usr/local/bin/firecracker
  install -m 0755 "release-$version-$ARCH/jailer-$version-$ARCH" /usr/local/bin/jailer
  rm -rf "release-$version-$ARCH"
fi
version="v$(firecracker --version | head -1 | grep -oE '[0-9]+\.[0-9]+\.[0-9]+')"

# Newest CI artifact matching a pattern. CI artifacts lag releases, so walk back
# from the installed minor version until one has them.
ci_key() {
  local pattern="$1" minor="${version#v1.}" key
  minor="${minor%%.*}"
  for (( m = minor; m >= minor - 5; m-- )); do
    key="$(curl -fsSL "$CI_BUCKET/?prefix=firecracker-ci/v1.$m/$ARCH/&list-type=2" \
      | grep -oE "firecracker-ci/v1\.$m/$ARCH/$pattern<" | tr -d '<' | sort -V | tail -1 || true)"
    [[ -n "$key" ]] && { echo "$key"; return; }
  done
  echo "error: no CI artifact matching $pattern" >&2
  return 1
}

if [[ ! -f vmlinux ]]; then
  key="$(ci_key 'vmlinux-[0-9]+\.[0-9]+\.[0-9]{1,3}')"
  echo "downloading kernel $key"
  curl -fsSL -o vmlinux "$CI_BUCKET/$key"
fi

if [[ ! -f rootfs.ext4 ]]; then
  key="$(ci_key 'ubuntu-[0-9]+\.[0-9]+\.squashfs')"
  echo "downloading rootfs $key"
  curl -fsSL -o rootfs.squashfs "$CI_BUCKET/$key"
  rm -rf squashfs-root
  unsquashfs -q rootfs.squashfs
  mkfs.ext4 -q -d squashfs-root -F rootfs.ext4 1G
  rm -rf squashfs-root rootfs.squashfs
fi

echo "ready: $(firecracker --version | head -1), artifacts in $DIR"
