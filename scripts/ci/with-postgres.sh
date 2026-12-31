#!/usr/bin/env bash
# Runs a command with TEST_DATABASE_URL and DATABASE_URL set to a throwaway local Postgres, then removes it.
#   bash scripts/ci/with-postgres.sh go test -race ./...
set -euo pipefail
bin="$(ls -d /usr/lib/postgresql/*/bin 2>/dev/null | sort -V | tail -n 1 || true)"
if [ -z "$bin" ]; then
  initdb="$(command -v initdb)" || { echo "Postgres is not installed." >&2; exit 2; }
  bin="$(dirname "$initdb")"
fi
dir="$(mktemp -d)"
cleanup() { "$bin/pg_ctl" -D "$dir/data" -m immediate stop >/dev/null 2>&1 || true; rm -rf "$dir"; }
trap cleanup EXIT
"$bin/initdb" -D "$dir/data" -U postgres -A trust >/dev/null
"$bin/pg_ctl" -D "$dir/data" -o "-c listen_addresses='' -k $dir" -l "$dir/log" -w start >/dev/null || { cat "$dir/log" >&2; exit 2; }
export DATABASE_URL="postgres:///postgres?host=$dir&user=postgres&sslmode=disable"
export TEST_DATABASE_URL="$DATABASE_URL"
"$@"
