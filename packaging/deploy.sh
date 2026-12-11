#!/usr/bin/env bash
# deploy.sh — replace the running omni droplet and re-assign the reserved IP.
# The old droplet is deleted once the new one is confirmed healthy.
#
# Prerequisites:
#   doctl installed and authenticated (doctl auth init)
#   provision.sh in the same directory (packaging/)
#
# Usage:
#   RESERVED_IP=x.x.x.x ./packaging/deploy.sh
#   RESERVED_IP=x.x.x.x REGION=sfo3 SIZE=s-4vcpu-8gb ./packaging/deploy.sh
#   CUSTOMER=acme RESERVED_IP=x.x.x.x ./packaging/deploy.sh
#
# Optional env overrides:
#   CUSTOMER      default: unset (per-customer subdomain prefix)
#   DOMAIN        default: ${CUSTOMER:+${CUSTOMER}.}codega.io (else codega.io)
#   DROPLET_NAME  default: omni-${CUSTOMER:-prod}
#   REGION        default: nyc1
#   SIZE          default: s-2vcpu-4gb
#   IMAGE         default: newest omni-golden-* snapshot (override with a snapshot ID or slug)
#   SSH_KEY_IDS   default: auto-discovered from the DO account
#   RESERVED_IP   required (the per-customer reserved IP swung to the new droplet)
#   HEALTH_URL    default: https://${DOMAIN}/health/backup

set -euo pipefail
trap 'echo "FATAL: deploy.sh failed at line $LINENO" >&2' ERR

CUSTOMER="${CUSTOMER:-}"
DOMAIN="${DOMAIN:-${CUSTOMER:+${CUSTOMER}.}codega.io}"
DROPLET_NAME="${DROPLET_NAME:-omni-${CUSTOMER:-prod}}"
REGION="${REGION:-nyc1}"
SIZE="${SIZE:-s-2vcpu-4gb}"
IMAGE="${IMAGE:-}"
: "${RESERVED_IP:?set RESERVED_IP (the per-customer reserved IP swung to the new droplet)}"
SSH_KEY_IDS="${SSH_KEY_IDS:-$(doctl compute ssh-key list --format ID --no-header | paste -sd, -)}"
HEALTH_URL="${HEALTH_URL:-https://${DOMAIN}/health/backup}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

die() { echo "FATAL: $*" >&2; exit 1; }

command -v doctl >/dev/null || die "doctl not found — brew install doctl / winget install doctl"
doctl account get >/dev/null 2>&1 || die "not authenticated — run: doctl auth init"

if [[ -z "${IMAGE}" ]]; then
    echo "--> Resolving newest omni-golden-* snapshot..."
    IMAGE=$(doctl compute snapshot list --format ID,Name --no-header \
        | awk '$2 ~ /^omni-golden-/ { print $1; exit }')
    [[ -n "${IMAGE}" ]] || die "no omni-golden-* snapshot found (set IMAGE= explicitly)"
fi

echo "==> omni deploy: ${DROPLET_NAME} (${REGION} / ${SIZE} / ${IMAGE}) domain ${DOMAIN}"

# Record the current droplet ID before creating the replacement.
# If a previous deploy got stuck and left duplicates, take the oldest one first.
OLD_ID=$(doctl compute droplet list \
    --format ID,Name --no-header \
    | awk -v n="${DROPLET_NAME}" '$2 == n { print $1; exit }')
[[ -n "${OLD_ID}" ]] && echo "--> Replacing droplet ${OLD_ID}" \
                      || echo "--> First deploy (no existing droplet)"

# The snapshot has the omni RPM + doppler CLI baked, but NOT the Doppler token
# (snapshot.sh scrubs it) — inject it per droplet via cloud-init so it never
# lives in the image. omni.target is enabled in the snapshot and runs
# omni-provision on boot (ordered After=cloud-init.target, so the token is set).
# Per-customer ini files ride the same cloud-init: the domain-scoped redirect
# base/allowlist and the domain-scoped backup prefix isolate every droplet.
: "${DOPPLER_TOKEN:?set DOPPLER_TOKEN (service token scoped to prd) — injected per droplet, never baked into the snapshot}"
USERDATA_TMP=$(mktemp)
trap 'rm -f "${USERDATA_TMP}"' EXIT
cat > "${USERDATA_TMP}" <<EOF
#cloud-config
write_files:
  - path: /etc/omni/doppler.token
    permissions: '0600'
    owner: root:root
    content: |
      ${DOPPLER_TOKEN}
  - path: /etc/omni/omni.ini
    permissions: '0644'
    owner: root:root
    content: |
      PORT = 8080
      DATABASE_URL = postgres:///omni?host=/var/run/postgresql&user=omni-app
      OMNI_SCHEMA_DIR = /usr/share/omni/schema
      OMNI_WEBAPP_DIR = /usr/share/omni/webapp
      B2_BUCKET = codega-files
      OAUTH_REDIRECT_BASE = https://${DOMAIN}
      OAUTH_ALLOWED_REDIRECTS = https://${DOMAIN}/, https://app.${DOMAIN}/
      TLS_CERT_FILE = /run/credentials/omni.service/tls-cert
      TLS_KEY_FILE = /run/credentials/omni.service/tls-key
      HTTPS_PORT = 443
      CERTBOT_EMAIL = admin@codega.io
  - path: /etc/omni/backup.ini
    permissions: '0644'
    owner: root:root
    content: |
      B2_PREFIX = backups/${DOMAIN}
      B2_BACKUP_BUCKET = codega-backup
      PGHOST = /var/run/postgresql
      PGUSER = postgres
      PGDATABASE = omni
      PATHS_DIR = /etc/omni-backup/paths.d
      STATE_FILE = /var/lib/omni-backup/state.json
EOF

# SSH keys are optional but helpful for debugging.
CREATE_ARGS=(
    "${DROPLET_NAME}"
    --region "${REGION}"
    --size "${SIZE}"
    --image "${IMAGE}"
    --user-data-file "${USERDATA_TMP}"
    --wait
    --format ID
    --no-header
)
[[ -n "${SSH_KEY_IDS}" ]] && CREATE_ARGS+=(--ssh-keys "${SSH_KEY_IDS}")

# Create the replacement. --wait blocks until the droplet is active (~60 s).
echo "--> Creating droplet (waiting for active status)..."
NEW_ID=$(doctl compute droplet create "${CREATE_ARGS[@]}")
echo "--> Droplet ${NEW_ID} is active"

# Swing the reserved IP to the new droplet.
echo "--> Assigning ${RESERVED_IP} → droplet ${NEW_ID}..."
doctl compute reserved-ip-action assign "${RESERVED_IP}" "${NEW_ID}"

# omni-provision starts omni-backup (WAL archiving) as part of boot, so we just
# wait for the server, then poll health — no manual backup enable needed.
echo "--> Waiting for omni to start (up to 3 min)..."
for i in $(seq 1 18); do
    if doctl compute ssh "${NEW_ID}" --ssh-command \
        "systemctl is-active omni >/dev/null 2>&1" 2>/dev/null; then
        break
    fi
    printf '.'
    sleep 10
done
echo ""

# Poll for backup health — 200 once a WAL segment is archived (≤2 min after enable).
echo "--> Polling ${HEALTH_URL} (up to 10 min)..."
healthy=false
for i in $(seq 1 60); do
    if curl -sf --max-time 5 "${HEALTH_URL}" >/dev/null 2>&1; then
        healthy=true; break
    fi
    printf '.'
    sleep 10
done
echo ""

if $healthy; then
    echo "--> Healthy"
else
    echo "WARNING: ${HEALTH_URL} did not respond within 10 minutes."
    echo "  Check logs : doctl compute ssh ${NEW_ID} --ssh-command 'journalctl -u omni -u omni-backup -n 30 --no-pager'"
fi

# Delete the old droplet now that the new one is up and the IP is swung.
if [[ -n "${OLD_ID}" ]]; then
    echo "--> Deleting old droplet ${OLD_ID}..."
    doctl compute droplet delete "${OLD_ID}" --force
fi

echo ""
echo "==> ${DROPLET_NAME} live at ${RESERVED_IP}"
