#!/usr/bin/env bash
# Restore codegen's Postgres from WAL-G: fetch a base backup into an empty
# data directory and arm WAL replay. Postgres replays archived WAL on the
# next start; for point-in-time recovery, add a recovery target as printed
# below. See docs/backup-recovery.md.
#
# Usage: restore.sh [BACKUP_NAME] [TARGET_DIR]
#   BACKUP_NAME  base backup to fetch (default: LATEST)
#   TARGET_DIR   empty directory to restore into (default: $PGDATA)
set -euo pipefail

ENV_FILE="${WALG_ENV_FILE:-/etc/codegen/wal-g.env}"
if [ ! -r "$ENV_FILE" ]; then
  echo "restore: cannot read WAL-G env file: $ENV_FILE" >&2
  exit 1
fi
set -a
. "$ENV_FILE"
set +a

BACKUP_NAME="${1:-LATEST}"
TARGET_DIR="${2:-${PGDATA:?PGDATA must be set in $ENV_FILE}}"

if [ -d "$TARGET_DIR" ] && [ -n "$(ls -A "$TARGET_DIR" 2>/dev/null)" ]; then
  echo "restore: $TARGET_DIR is not empty — refusing to overwrite" >&2
  exit 1
fi
mkdir -p "$TARGET_DIR"

echo "restore: fetching base backup '$BACKUP_NAME' into $TARGET_DIR"
wal-g backup-fetch "$TARGET_DIR" "$BACKUP_NAME"

# Arm archive recovery: restore_command pulls archived WAL back from B2, and
# recovery.signal makes Postgres start in recovery mode (PG 12+).
cat > "$TARGET_DIR/postgresql.auto.conf" <<'EOF'
restore_command = 'wal-g wal-fetch %f %p'
EOF
touch "$TARGET_DIR/recovery.signal"

echo "restore: base backup in place."
echo "restore: for point-in-time recovery, append a target to"
echo "         $TARGET_DIR/postgresql.auto.conf before starting Postgres, e.g.:"
echo "           recovery_target_time = '2026-05-21 14:00:00+00'"
echo "         Without one, recovery replays all archived WAL (latest state)."
echo "restore: then start Postgres on $TARGET_DIR; it replays WAL and opens."
