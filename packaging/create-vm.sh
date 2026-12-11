#!/usr/bin/env bash
# create-vm.sh — create a fresh omni droplet from the BASE OS image and let
# cloud-init run provision.sh on it (installs the latest omni RPM from B2, pulls
# secrets from Doppler, brings up the services). This is the "create the VM" /
# provision step of the lifecycle:
#
#     create-vm.sh  →  snapshot.sh  →  deploy.sh
#
# After the box is healthy, bake it into a golden image with packaging/snapshot.sh,
# then packaging/deploy.sh rolls production droplets from that snapshot.
#
# Run from your workstation (needs doctl authenticated). You never run
# provision.sh locally — this hands it to the droplet as cloud-init user-data,
# where it runs as root on Rocky Linux.
#
# By default it also assigns the reserved IP to the new box (so it's reachable at
# your domain as soon as provisioning finishes) and waits for it to come up
# healthy. Set RESERVED_IP= to skip that — e.g. for a throwaway box you only
# intend to snapshot.
#
# Usage:
#   ./packaging/create-vm.sh
#   DROPLET_NAME=omni-build RESERVED_IP= SIZE=s-2vcpu-4gb ./packaging/create-vm.sh
#   CUSTOMER=acme ./packaging/create-vm.sh   (domain acme.codega.io, droplet omni-acme)
#
# Optional env overrides:
#   CUSTOMER      default: unset (per-customer subdomain prefix)
#   DOMAIN        default: ${CUSTOMER:+${CUSTOMER}.}codega.io (else codega.io)
#   DROPLET_NAME  default: omni-${CUSTOMER:-prod}
#   REGION        default: nyc1
#   SIZE          default: s-2vcpu-4gb
#   IMAGE         default: rockylinux-10-x64   (base OS slug — NOT a snapshot)
#   SSH_KEY_IDS   default: auto-discovered from the DO account
#   RESERVED_IP   default: unset (optional here; assigned to the new box when set)
#   HEALTH_URL    default: https://${DOMAIN}/health/backup

set -euo pipefail
trap 'echo "FATAL: create-vm.sh failed at line $LINENO" >&2' ERR

CUSTOMER="${CUSTOMER:-}"
DOMAIN="${DOMAIN:-${CUSTOMER:+${CUSTOMER}.}codega.io}"
DROPLET_NAME="${DROPLET_NAME:-omni-${CUSTOMER:-prod}}"
REGION="${REGION:-nyc1}"
SIZE="${SIZE:-s-2vcpu-4gb}"
IMAGE="${IMAGE:-rockylinux-10-x64}"
SSH_KEY_IDS="${SSH_KEY_IDS:-$(doctl compute ssh-key list --format ID --no-header | paste -sd, -)}"
RESERVED_IP="${RESERVED_IP:-}"
HEALTH_URL="${HEALTH_URL:-https://${DOMAIN}/health/backup}"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BOOTSTRAP="${SCRIPT_DIR}/cloud-init.sh"

die() { echo "FATAL: $*" >&2; exit 1; }

command -v doctl >/dev/null || die "doctl not found — winget install doctl / brew install doctl"
command -v envsubst >/dev/null || die "envsubst not found — install gettext"
doctl account get >/dev/null 2>&1 || die "not authenticated — run: doctl auth init"
[[ -f "${BOOTSTRAP}" ]] || die "cloud-init.sh not found at ${BOOTSTRAP}"

# The ONLY value this needs is DOPPLER_TOKEN — a Doppler *service token* scoped
# to the prd config. The box uses it to pull every other secret at runtime, so
# nothing else is baked into cloud-init. Create one and pass it in:
#   DOPPLER_TOKEN=$(doppler configs tokens create ci --config prd --plain) \
#       ./packaging/create-vm.sh
: "${DOPPLER_TOKEN:?set DOPPLER_TOKEN (a Doppler service token scoped to prd)}"

# Render cloud-init.sh: substitute ONLY ${DOPPLER_TOKEN}. Everything else inside
# the script (API_URL, AUTH, B2TOKEN, ...) is a shell local that must survive
# untouched, so we name only DOPPLER_TOKEN.
#
# Guard: the GPG key and repo file are embedded in cloud-init.sh (a bare box
# has no checkout). Refuse when the inlined copies drift from packaging/.
awk '/<<.OMNI_GPG_KEY_EOF/{flag=1;next}/^OMNI_GPG_KEY_EOF$/{flag=0}flag' "${BOOTSTRAP}" | diff -u "${SCRIPT_DIR}/RPM-GPG-KEY-omni" - >/dev/null || die "cloud-init.sh embedded GPG key drifted from packaging/RPM-GPG-KEY-omni — re-embed it"
awk '/<<.OMNI_REPO_EOF/{flag=1;next}/^OMNI_REPO_EOF$/{flag=0}flag' "${BOOTSTRAP}" | diff -u "${SCRIPT_DIR}/omni.repo" - >/dev/null || die "cloud-init.sh embedded repo file drifted from packaging/omni.repo — re-embed it"
USERDATA_TMP=$(mktemp)
trap 'rm -f "${USERDATA_TMP}"' EXIT
envsubst '${DOPPLER_TOKEN}' < "${BOOTSTRAP}" > "${USERDATA_TMP}"
if grep -q 'packaging/' "${USERDATA_TMP}"; then
    die "rendered cloud-init user-data still references packaging/ — cloud-init.sh must be self-contained"
fi

# Refuse to create a duplicate name: snapshot.sh and deploy.sh match droplets by
# name and would pick an arbitrary one. Override with DROPLET_NAME= for a
# throwaway builder box (then run snapshot.sh with the same DROPLET_NAME).
EXISTING=$(doctl compute droplet list --format ID,Name --no-header \
    | awk -v n="${DROPLET_NAME}" '$2 == n { print $1 }')
[[ -z "${EXISTING}" ]] || die "a droplet named '${DROPLET_NAME}' already exists (id ${EXISTING}).
       Delete it:  doctl compute droplet delete ${EXISTING}
       or use a different name:  DROPLET_NAME=omni-build ./packaging/create-vm.sh"

echo "==> Creating ${DROPLET_NAME} (${REGION} / ${SIZE} / ${IMAGE})"
echo "    cloud-init will run cloud-init.sh on first boot (installs the omni RPM; omni-provision does the rest)."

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

echo "--> Creating droplet (waiting for active status, ~60s)..."
NEW_ID=$(doctl compute droplet create "${CREATE_ARGS[@]}")
[[ -n "${NEW_ID}" ]] || die "droplet create returned no ID"
IP=$(doctl compute droplet get "${NEW_ID}" --format PublicIPv4 --no-header)
echo "--> Droplet ${NEW_ID} is active (ephemeral IP ${IP})"

# Point the reserved IP — and therefore the domain — at the new box by default,
# so it's reachable at your domain as soon as provisioning finishes. Set
# RESERVED_IP= to skip (e.g. a throwaway box you only intend to snapshot).
if [[ -n "${RESERVED_IP}" ]]; then
    echo "--> Assigning reserved IP ${RESERVED_IP} → droplet ${NEW_ID}..."
    doctl compute reserved-ip-action assign "${RESERVED_IP}" "${NEW_ID}"
fi

echo ""
echo "    cloud-init.sh now runs in the background (~2–4 min): installs the omni RPM,"
echo "    then omni-provision pulls secrets, restores the DB, and starts the services."

# Best-effort: wait for a healthy server at the domain so you know when it's live.
if [[ -n "${RESERVED_IP}" ]]; then
    echo "--> Polling ${HEALTH_URL} (up to 10 min)..."
    healthy=false
    for _ in $(seq 1 60); do
        if curl -sf --max-time 5 "${HEALTH_URL}" >/dev/null 2>&1; then
            healthy=true; break
        fi
        printf '.'
        sleep 10
    done
    echo ""
    if ${healthy}; then
        echo "==> Healthy — ${DROPLET_NAME} is live at ${RESERVED_IP} (and your domain)."
    else
        echo "WARNING: ${HEALTH_URL} did not respond within 10 min — provisioning may still"
        echo "  be running, or it failed. Inspect:"
        echo "    doctl compute ssh ${NEW_ID} --ssh-command 'cloud-init status'"
        echo "    doctl compute ssh ${NEW_ID} --ssh-command 'journalctl -b -u cloud-final -e'"
    fi
fi

echo ""
echo "Verify omni + the new tables, and name your first operator:"
echo "  doctl compute ssh ${NEW_ID} --ssh-command \"sudo -u omni-app /usr/bin/omni signup-rule list\""
echo "  doctl compute ssh ${NEW_ID} --ssh-command \\"
echo "    \"sudo -u omni-app /usr/bin/omni admin grant --email <you@yourdomain>\""
echo ""
echo "When you're happy, bake the golden image:   bash packaging/snapshot.sh"
echo "Then future rolls boot from it:             ./packaging/deploy.sh"
