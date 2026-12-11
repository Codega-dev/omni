#!/usr/bin/env bash
# Nightly base backup for codegen's Postgres, pushed to Backblaze B2 via
# WAL-G, then pruned to a 30-backup window. Intended to run from cron — see
# docs/backup-recovery.md. Exits non-zero if the backup or prune fails.
set -euo pipefail

ENV_FILE="${WALG_ENV_FILE:-/etc/codegen/wal-g.env}"
if [ ! -r "$ENV_FILE" ]; then
  echo "backup: cannot read WAL-G env file: $ENV_FILE" >&2
  exit 1
fi
set -a
. "$ENV_FILE"
set +a

: "${PGDATA:?PGDATA must be set in $ENV_FILE}"

echo "backup: $(date -u +%FT%TZ) pushing base backup of $PGDATA"
wal-g backup-push "$PGDATA"

# Keep the 30 most recent base backups. With one backup per night that is
# roughly a 30-day window; WAL segments older than the oldest retained
# backup are purged in the same pass.
echo "backup: pruning to the 30 most recent base backups"
wal-g delete retain FULL 30 --confirm

echo "backup: $(date -u +%FT%TZ) done"
