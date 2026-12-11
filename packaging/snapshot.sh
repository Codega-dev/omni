#!/usr/bin/env bash
# snapshot.sh — build a golden image from the running omni droplet.
#
# Before snapshotting:
#   - stops omni-backup.service and omni.service;
#   - drops the omni database and removes /var/lib/omni-backup/state.json so
#     no customer/builder data or backup state is baked into the golden image;
#   - scrubs all secret env files;
#   - cleans RPM caches and cloud-init state.
#
# deploy.sh resolves the newest omni-golden-* snapshot dynamically when IMAGE
# is unset, so this script no longer patches deploy.sh.
#
# Usage:
#   bash packaging/snapshot.sh
#   DROPLET_NAME=omni-acme SNAPSHOT_NAME=omni-golden-acme-20261020 bash packaging/snapshot.sh

set -euo pipefail
trap 'echo "FATAL: snapshot.sh failed at line $LINENO" >&2' ERR

DROPLET_NAME="${DROPLET_NAME:-omni-prod}"
SNAPSHOT_NAME="${SNAPSHOT_NAME:-omni-golden-$(date +%Y%m%d)}"

die() { echo "FATAL: $*" >&2; exit 1; }

command -v doctl >/dev/null || die "doctl not found"
doctl account get >/dev/null 2>&1 || die "not authenticated — run: doctl auth init"

DROPLET_ID=$(doctl compute droplet list \
    --format ID,Name --no-header \
    | awk -v n="${DROPLET_NAME}" '$2 == n { print $1; exit }')
[[ -n "${DROPLET_ID}" ]] || die "droplet '${DROPLET_NAME}' not found"

echo "==> Building golden image from ${DROPLET_NAME} (${DROPLET_ID})"
echo "    Snapshot name: ${SNAPSHOT_NAME}"

# Stop services so the snapshot captures no running state.
echo "--> Stopping omni-backup.service and omni.service..."
doctl compute ssh "${DROPLET_ID}" --ssh-command \
    "systemctl stop omni-backup.service omni.service 2>/dev/null || true"

# Drop the builder/customer database and backup state so the golden image
# carries no data.
echo "--> Dropping omni database and backup state..."
doctl compute ssh "${DROPLET_ID}" --ssh-command \
    "sudo -u postgres psql -c 'DROP DATABASE IF EXISTS omni' && rm -f /var/lib/omni-backup/state.json"

# Clean up downloaded RPMs and dnf cache — no point including them in the image.
echo "--> Cleaning up RPMs and package cache..."
doctl compute ssh "${DROPLET_ID}" --ssh-command \
    "rm -rf /var/cache/omni-rpms && dnf clean all"

# Scrub runtime secrets so the golden image carries none. On the next boot
# omni-provision regenerates secrets from Doppler (using the per-droplet
# DOPPLER_TOKEN deploy.sh's cloud-init writes).
echo "--> Scrubbing secrets from the image..."
doctl compute ssh "${DROPLET_ID}" --ssh-command \
    "rm -f /etc/omni/doppler.token /etc/omni/doppler.env /etc/omni/secrets.env /etc/omni/backup.env /etc/omni/*-secrets.env /etc/letsencrypt/do-credentials.ini"

# Clean cloud-init state so a droplet from this snapshot runs its own cloud-init
# fresh. deploy.sh passes per-customer user-data (Doppler token, omni.ini,
# backup.ini) that cloud-init writes before omni-provision — enabled via
# omni.target — runs on boot.
echo "--> Cleaning cloud-init state..."
doctl compute ssh "${DROPLET_ID}" --ssh-command \
    "cloud-init clean"

# Take the snapshot. --wait blocks until complete (typically 3-5 minutes).
echo "--> Taking snapshot (this takes a few minutes)..."
doctl compute droplet-action snapshot "${DROPLET_ID}" \
    --snapshot-name "${SNAPSHOT_NAME}" \
    --wait

echo ""
echo "==> Done. Future deploys resolve the newest omni-golden-* snapshot automatically."
echo "    To pin one: IMAGE=<snapshot-id> bash packaging/deploy.sh"
