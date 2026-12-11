#!/usr/bin/env bash
# One-time dev environment setup for codegen on CentOS 10 (Stream) +
# WSL2. Installs Postgres + atlas, creates the live and atlas-planning
# databases, enables the ltree extension. Idempotent — safe to re-run.
#
# Usage:
#   ./scripts/dev-setup.sh
#
# After it succeeds, `go run ./cmd/dev apply` materialises the schema.
# Configuration comes from configs/*.ini (configs/omni.dev.ini matches the
# database this creates); secrets go in the repo-root .env, which the
# server reads itself — nothing needs exporting.
set -euo pipefail

PG_USER=postgres
PG_PASS=postgres
PG_PORT=5432
DB_LIVE=omni
DB_ATLAS=omni_atlas_dev

echo "==> Postgres 16 + contrib"
if ! command -v psql >/dev/null; then
    sudo dnf install -y postgresql-server postgresql-contrib
fi

echo "==> Initializing Postgres data dir (if needed)"
# The data dir is owned by postgres:postgres mode 700, so a plain
# `[ -f ... ]` from the invoking user always reports "missing" —
# delegate the existence check to sudo.
if ! sudo test -f /var/lib/pgsql/data/PG_VERSION; then
    sudo postgresql-setup --initdb
else
    echo "    /var/lib/pgsql/data already initialized — skipping"
fi

echo "==> pg_hba.conf — allow password auth from localhost"
HBA=/var/lib/pgsql/data/pg_hba.conf
sudo sed -i \
    -e 's|^host\s\+all\s\+all\s\+127.0.0.1/32\s\+ident|host all all 127.0.0.1/32 md5|' \
    -e 's|^host\s\+all\s\+all\s\+::1/128\s\+ident|host all all ::1/128 md5|' \
    -e 's|^local\s\+all\s\+all\s\+peer|local all all md5|' \
    "$HBA"

echo "==> Starting Postgres"
if command -v systemctl >/dev/null && systemctl --no-pager status >/dev/null 2>&1; then
    sudo systemctl enable --now postgresql
    sudo systemctl restart postgresql
else
    # WSL without systemd — start manually
    sudo -u postgres /usr/bin/pg_ctl -D /var/lib/pgsql/data -l /tmp/pg.log restart \
        || sudo -u postgres /usr/bin/pg_ctl -D /var/lib/pgsql/data -l /tmp/pg.log start
fi

# Wait for Postgres to accept connections
for _ in {1..10}; do
    if PGPASSWORD="$PG_PASS" psql -h localhost -U "$PG_USER" -d postgres -c '\q' 2>/dev/null; then
        break
    fi
    sleep 1
done

echo "==> Set postgres password"
sudo -u postgres psql -c "ALTER USER $PG_USER WITH PASSWORD '$PG_PASS';"

echo "==> Create databases (if missing) and enable ltree"
for db in "$DB_LIVE" "$DB_ATLAS"; do
    if ! sudo -u postgres psql -lqt | cut -d \| -f 1 | grep -qw "$db"; then
        sudo -u postgres createdb "$db"
        echo "    created $db"
    else
        echo "    $db already exists"
    fi
    sudo -u postgres psql -d "$db" -c "CREATE EXTENSION IF NOT EXISTS ltree;" >/dev/null
done

echo "==> Atlas CLI"
if ! command -v atlas >/dev/null; then
    curl -sSf https://atlasgo.sh | sh
    echo "    atlas installed; ensure the install dir is on PATH"
fi

cat <<EOF

==> Setup complete.

Configuration lives in configs/*.ini (configs/omni.dev.ini already points
at this database); put secrets (B2_KEY_ID, B2_APP_KEY, ...) in .env.

Next steps:
  1. go run ./cmd/dev apply     # apply schema (only after schema changes)
  2. go run ./cmd/omni dev      # blocks; serves on :8080 and runs the enabled plugins
EOF
