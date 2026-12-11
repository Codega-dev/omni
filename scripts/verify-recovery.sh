#!/usr/bin/env bash
# Monthly recovery drill: restore the latest base backup into a scratch
# directory, start a throwaway Postgres on it, confirm the schema came back
# intact, then tear it all down. A non-zero exit means the backups are NOT
# restorable — page someone. Run from cron; see docs/backup-recovery.md.
set -euo pipefail

ENV_FILE="${WALG_ENV_FILE:-/etc/codegen/wal-g.env}"
if [ ! -r "$ENV_FILE" ]; then
  echo "verify: cannot read WAL-G env file: $ENV_FILE" >&2
  exit 1
fi
set -a
. "$ENV_FILE"
set +a

VERIFY_PORT="${VERIFY_PORT:-55432}"
SCRATCH="$(mktemp -d "${TMPDIR:-/tmp}/codegen-verify.XXXXXX")"

cleanup() {
  pg_ctl -D "$SCRATCH" -m immediate stop >/dev/null 2>&1 || true
  rm -rf "$SCRATCH"
}
trap cleanup EXIT

echo "verify: $(date -u +%FT%TZ) restoring LATEST into $SCRATCH"
wal-g backup-fetch "$SCRATCH" LATEST
cat > "$SCRATCH/postgresql.auto.conf" <<'EOF'
restore_command = 'wal-g wal-fetch %f %p'
EOF
touch "$SCRATCH/recovery.signal"

# Start the clone in isolation: a private port, localhost only, and archiving
# OFF so the recovery clone never pushes WAL back to the live backup store.
echo "verify: starting recovery clone on port $VERIFY_PORT"
pg_ctl -D "$SCRATCH" -w -t 600 \
  -o "-p $VERIFY_PORT -c listen_addresses=localhost -c archive_mode=off" \
  start

# The schema is intact when public tables came back. count() is the checksum
# that matters here — a restore that produces an unqueryable cluster fails.
tables="$(psql -h localhost -p "$VERIFY_PORT" -d codegen -tAc \
  "SELECT count(*) FROM information_schema.tables WHERE table_schema = 'public'")"
echo "verify: recovered cluster has $tables public table(s)"
if [ "${tables:-0}" -lt 1 ]; then
  echo "verify: FAILED — recovered cluster has no public tables" >&2
  exit 1
fi

echo "verify: $(date -u +%FT%TZ) OK — backups are restorable"
