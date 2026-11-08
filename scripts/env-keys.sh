#!/usr/bin/env bash
# Fills in the platform's generated secrets in an env file (default .env): each key
# below that's missing or empty gets a random value; ones already set are kept.
#
#   S3_ACCESS_KEY, S3_SECRET_KEY: object storage's admin credentials (the API refuses to
#   start without them, unless S3_ALLOW_ANONYMOUS=true).
#   POSTGRES_PASSWORD, NATS_PASSWORD, CLICKHOUSE_PASSWORD, VALKEY_PASSWORD: the backing
#   services' passwords (compose.yaml reads them), and
#   DATABASE_URL, NATS_URL, CLICKHOUSE_URL, VALKEY_URL carrying them to the API and the
#   edge router.
#   EDGE_SECRET: what the edge router proves itself to the API with.
set -euo pipefail

file=${1:-.env}
[ -f "$file" ] || { echo "env-keys: $file doesn't exist" >&2; exit 1; }

# get_key KEY: KEY's value in the file ("" if it has none).
get_key() {
  grep -E "^$1=" "$file" | tail -n 1 | cut -d= -f2- || true
}

# put_key KEY VALUE: sets KEY to VALUE in the file, in place if it's there.
put_key() {
  local key=$1 value=$2
  if grep -qE "^${key}=" "$file"; then
    local tmp
    tmp=$(mktemp "${file}.XXXXXX")
    awk -v k="$key" -v v="$value" 'index($0, k "=") == 1 { print k "=" v; next } { print }' "$file" >"$tmp"
    cat "$tmp" >"$file" && rm -f "$tmp"
  else
    printf '%s=%s\n' "$key" "$value" >>"$file"
  fi
}

# set_key KEY VALUE: VALUE for KEY unless the file already gives KEY a value.
set_key() {
  [ -n "$(get_key "$1")" ] && return
  put_key "$1" "$2"
  echo "env-keys: set $1 in $file"
}

secret() { openssl rand -hex 24; }

set_key S3_ACCESS_KEY "TM$(openssl rand -hex 9 | tr 'a-f' 'A-F')"
set_key S3_SECRET_KEY "$(secret)"
for key in POSTGRES_PASSWORD NATS_PASSWORD CLICKHOUSE_PASSWORD VALKEY_PASSWORD EDGE_SECRET; do
  set_key "$key" "$(secret)"
done
set_key DATABASE_URL "postgres://tarmac:$(get_key POSTGRES_PASSWORD)@localhost:5432/tarmac"
set_key NATS_URL "nats://tarmac:$(get_key NATS_PASSWORD)@localhost:4222"
set_key CLICKHOUSE_URL "http://tarmac:$(get_key CLICKHOUSE_PASSWORD)@localhost:8123/?database=tarmac"
set_key VALKEY_URL "redis://:$(get_key VALKEY_PASSWORD)@localhost:6379"
