#!/usr/bin/env bash
# Installs a pinned Railpack (auto-detecting app builder) into .tools/bin, checksum-verified.
set -euo pipefail

VERSION=v0.43.0
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
BIN="$ROOT/.tools/bin"

if [[ -x "$BIN/railpack" ]] && "$BIN/railpack" --version 2>/dev/null | grep -q "${VERSION#v}"; then
  exit 0
fi

case "$(uname -m)" in
  arm64) arch=arm64 ;;
  x86_64) arch=x86_64 ;;
  *) echo "unsupported arch $(uname -m)" >&2; exit 1 ;;
esac
asset="railpack-$VERSION-$arch-apple-darwin.tar.gz"
base="https://github.com/railwayapp/railpack/releases/download/$VERSION"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
curl -fsSL -o "$tmp/$asset" "$base/$asset"
curl -fsSL -o "$tmp/checksums.txt" "$base/checksums.txt"
(cd "$tmp" && grep " $asset\$" checksums.txt | shasum -a 256 -c - >/dev/null)

mkdir -p "$BIN"
tar -xzf "$tmp/$asset" -C "$tmp"
install -m 0755 "$(find "$tmp" -type f -name railpack | head -1)" "$BIN/railpack"
echo "installed $("$BIN/railpack" --version)"
