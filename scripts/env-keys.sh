#!/usr/bin/env bash
# Fills in the platform's generated secrets in an env file (default .env): each key
# below that's missing or empty gets a random value; ones already set are kept.
#
#   S3_ACCESS_KEY, S3_SECRET_KEY: object storage's admin credentials (the API refuses to
#   start without them, unless S3_ALLOW_ANONYMOUS=true).
#   REGISTRY_PASSWORD: the platform's credential for the API's registry token endpoint.
#   POSTGRES_PASSWORD, NATS_PASSWORD, CLICKHOUSE_PASSWORD, VALKEY_PASSWORD: the backing
#   services' passwords (compose.yaml reads them), and
#   DATABASE_URL, NATS_URL, CLICKHOUSE_URL, VALKEY_URL carrying them to the API and the
#   edge router. A URL that's empty, or still the old password-less default, is (re)written.
#   EDGE_SECRET: what the edge router proves itself to the API with.
#   DASHBOARD_URL: moved off the old localhost default to the dashboard's own host.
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

# set_key KEY VALUE: VALUE for KEY unless the file already gives KEY a value. The keys
# it generates are listed in $generated.
generated=""
set_key() {
  [ -n "$(get_key "$1")" ] && return
  put_key "$1" "$2"
  generated="$generated $1"
  echo "env-keys: generated $1 in $file"
}

# set_url KEY OLD NEW: NEW for KEY when the file gives it no value or OLD (the default
# from before the services had passwords); any other value is the operator's and kept.
set_url() {
  local key=$1 old=$2 new=$3 cur
  cur=$(get_key "$key")
  if [ -z "$cur" ]; then
    put_key "$key" "$new"
    echo "env-keys: set $key in $file"
  elif [ "$cur" = "$old" ]; then
    put_key "$key" "$new"
    echo "env-keys: $key in $file now carries its generated password"
    return 10
  fi
}

secret() { openssl rand -hex 24; }

set_key S3_ACCESS_KEY "TM$(openssl rand -hex 9 | tr 'a-f' 'A-F')"
set_key S3_SECRET_KEY "$(secret)"
for key in POSTGRES_PASSWORD NATS_PASSWORD CLICKHOUSE_PASSWORD VALKEY_PASSWORD REGISTRY_PASSWORD; do
  set_key "$key" "$(secret)"
done
set_key EDGE_SECRET "$(secret)"
if [ "$(get_key DASHBOARD_URL)" = "http://localhost:8080" ]; then
  put_key DASHBOARD_URL "http://tarmac.localhost:8080"
  echo "env-keys: DASHBOARD_URL in $file is now http://tarmac.localhost:8080 (apps on localhost" \
    "ports got the dashboard's cookies); point the GitHub App's callback and setup URLs there" >&2
fi

pg=0
set_url DATABASE_URL "postgres://tarmac:tarmac@localhost:5432/tarmac" \
  "postgres://tarmac:$(get_key POSTGRES_PASSWORD)@localhost:5432/tarmac" || pg=$?
set_url NATS_URL "nats://localhost:4222" "nats://tarmac:$(get_key NATS_PASSWORD)@localhost:4222" || true
set_url CLICKHOUSE_URL "http://tarmac:tarmac@localhost:8123/?database=tarmac" \
  "http://tarmac:$(get_key CLICKHOUSE_PASSWORD)@localhost:8123/?database=tarmac" || true
set_url VALKEY_URL "redis://localhost:6379" "redis://:$(get_key VALKEY_PASSWORD)@localhost:6379" || true

# The database's volume keeps the password it was made with: a new one here (or a URL
# moved off the old default) needs `just db-password` on an install that already has one.
case " $generated " in *" POSTGRES_PASSWORD "*) pg=10 ;; esac
if [ "$pg" = 10 ]; then
  echo "env-keys: if this install already has a platform database, it still has its old password;" \
    "run \`just db-password\` once to give it the new one (README.md, Service passwords)" >&2
fi
