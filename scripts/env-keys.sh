#!/usr/bin/env bash
# Fills in the platform's generated secrets in an env file (default .env): each key
# below that's missing or empty gets a random value; ones already set are kept.
#
#   S3_ACCESS_KEY, S3_SECRET_KEY: object storage's admin credentials (the API refuses to
#   start without them, unless S3_ALLOW_ANONYMOUS=true).
set -euo pipefail

file=${1:-.env}
[ -f "$file" ] || { echo "env-keys: $file doesn't exist" >&2; exit 1; }

# set_key KEY VALUE: VALUE for KEY unless the file already gives KEY a value.
set_key() {
  local key=$1 value=$2
  if grep -qE "^${key}=.+" "$file"; then
    return
  fi
  if grep -qE "^${key}=" "$file"; then
    local tmp
    tmp=$(mktemp "${file}.XXXXXX")
    awk -v k="$key" -v v="$value" 'index($0, k "=") == 1 && length($0) == length(k) + 1 { print k "=" v; next } { print }' "$file" >"$tmp"
    cat "$tmp" >"$file" && rm -f "$tmp"
  else
    printf '%s=%s\n' "$key" "$value" >>"$file"
  fi
  echo "env-keys: generated $key in $file"
}

set_key S3_ACCESS_KEY "TM$(openssl rand -hex 9 | tr 'a-f' 'A-F')"
set_key S3_SECRET_KEY "$(openssl rand -hex 24)"
