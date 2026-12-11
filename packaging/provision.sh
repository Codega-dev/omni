#!/usr/bin/env bash
# provision.sh — DEPRECATED. Superseded by cloud-init.sh + `omni provision`.
#
# The bootstrap is now cloud-init.sh (installs the omni RPM only) handing off to
# omni-provision.service, which does secrets, Postgres, restore, TLS, the server,
# and plugins in Go. create-vm.sh renders cloud-init.sh, not this file. Kept only
# for reference of the bits not yet ported to Go — the B2 TLS-cert cache
# (restore/upload the letsencrypt tarball) and SSH host-key pinning. Do NOT wire
# this back into create-vm.sh.
#
# ---- original header ----
# provision.sh — bootstrap the omni stack on Rocky Linux 9/10.
# Rendered by create-vm.sh, which substituted secret placeholders from Doppler
# before sending it to the VM as cloud-init user-data.
#
# To generate random secrets:  openssl rand -hex 32

set -euo pipefail
trap 'rc=$?; echo "FATAL: provision.sh failed at line $LINENO (exit $rc)" >&2' ERR

# Cloud-init runs without a login environment; HOME may be unset.
export HOME=/root

die() { echo ""; echo "FATAL: $*" >&2; exit 1; }

# ---------------------------------------------------------------------------- #
# Pinned SSH host key — injected by Doppler as SSH_HOST_KEY (private) and      #
# SSH_HOST_KEY_PUB (public, one line). Generate with:                          #
#   ssh-keygen -t ed25519 -N '' -f omni_host_ed25519                           #
# Add the .pub to ~/.ssh/known_hosts once, keyed by hostname.                  #
# ---------------------------------------------------------------------------- #

if printf '%s' "${SSH_HOST_KEY}" | grep -q 'BEGIN OPENSSH PRIVATE KEY'; then
    install -m 0600 -o root -g root /dev/null /etc/ssh/ssh_host_ed25519_key
    printf '%s\n' "${SSH_HOST_KEY}"     > /etc/ssh/ssh_host_ed25519_key
    install -m 0644 -o root -g root /dev/null /etc/ssh/ssh_host_ed25519_key.pub
    printf '%s\n' "${SSH_HOST_KEY_PUB}" > /etc/ssh/ssh_host_ed25519_key.pub
    # Drop the auto-generated rsa/ecdsa keys so the server only ever presents
    # the pinned ed25519 identity — otherwise a client negotiating ECDSA would
    # still hit a stale-key mismatch (the exact ECDSA warning we saw).
    rm -f /etc/ssh/ssh_host_rsa_key*  /etc/ssh/ssh_host_ecdsa_key*
    systemctl restart sshd
else
    echo "WARNING: SSH host key not pinned — placeholder still in provision.sh; " \
         "this box will present a fresh key and clients will see a host-key change." >&2
fi

# System packages (curl + jq needed for B2 API calls below)
# PostgreSQL 18 comes from PGDG, TimescaleDB from Timescale's repo — never the
# distro PostgreSQL. (This script is deprecated — cloud-init.sh is the live
# bootstrap — but is kept aligned with it.)
EL_MAJOR="$(rpm -E '%{rhel}')"
dnf install -y epel-release
dnf install -y "https://download.postgresql.org/pub/repos/yum/reporpms/EL-${EL_MAJOR}-x86_64/pgdg-redhat-repo-latest.noarch.rpm"
cat > /etc/yum.repos.d/timescale_timescaledb.repo <<TIMESCALE_EOF
[timescale_timescaledb]
name=timescale_timescaledb
baseurl=https://packagecloud.io/timescale/timescaledb/el/${EL_MAJOR}/\$basearch
repo_gpgcheck=1
gpgcheck=0
enabled=1
gpgkey=https://packagecloud.io/timescale/timescaledb/gpgkey
sslverify=1
sslcacert=/etc/pki/tls/certs/ca-bundle.crt
metadata_expire=300
TIMESCALE_EOF
if [ "${EL_MAJOR}" = "10" ]; then
    # EL10 AppStream also ships postgresql18-* (distro layout); PGDG is
    # authoritative here, so keep AppStream's copies out.
    dnf install -y dnf-plugins-core
    dnf config-manager --save --setopt "appstream.excludepkgs=postgresql18*"
else
    # The EL9 built-in postgresql module would shadow PGDG; disable it.
    dnf -qy module disable postgresql
fi
dnf install -y curl jq \
    postgresql18-server postgresql18-contrib postgresql18 \
    timescaledb-2-postgresql-18 timescaledb-2-loader-postgresql-18 \
    pgvector_18 \
    certbot python3-certbot-dns-digitalocean firewalld

# Open HTTPS (and HTTP for redirects / ACME challenges).
systemctl enable firewalld
systemctl start firewalld || true
if firewall-cmd --state 2>/dev/null | grep -q running; then
    firewall-cmd --permanent --add-service=https
    firewall-cmd --permanent --add-service=http
    firewall-cmd --reload
else
    echo "WARNING: firewalld not running — skipping firewall rules (non-systemd environment?)"
fi

# TLS certificate — restore from B2 on re-provisions; issue via certbot
# (DNS-01, ~90 s) on first provision and upload for future use.
# certbot-renew.timer handles 90-day renewals; the deploy hook re-uploads.
BACKUP_AUTH=$(curl -sf -u "${B2_BACKUP_KEY_ID}:${B2_BACKUP_APP_KEY}" \
    https://api.backblazeb2.com/b2api/v2/b2_authorize_account) \
    || die "B2 backup auth failed — check B2_BACKUP_KEY_ID/B2_BACKUP_APP_KEY"
BACKUP_API_URL=$(printf '%s' "${BACKUP_AUTH}" | jq -r .apiUrl)
BACKUP_DL_URL=$(printf '%s'  "${BACKUP_AUTH}" | jq -r .downloadUrl)
BACKUP_TOKEN=$(printf '%s'   "${BACKUP_AUTH}" | jq -r .authorizationToken)
BACKUP_ACCOUNT=$(printf '%s' "${BACKUP_AUTH}" | jq -r .accountId)
BACKUP_BUCKET_ID=$(curl -sf \
    -H "Authorization: ${BACKUP_TOKEN}" \
    "${BACKUP_API_URL}/b2api/v2/b2_list_buckets" \
    --data "{\"accountId\":\"${BACKUP_ACCOUNT}\",\"bucketName\":\"${B2_BACKUP_BUCKET}\"}" \
    | jq -r '.buckets[0].bucketId')

CERT_TMP=$(mktemp)
if curl -sf \
    -H "Authorization: ${BACKUP_TOKEN}" \
    "${BACKUP_DL_URL}/file/${B2_BACKUP_BUCKET}/certs/letsencrypt.tar.gz" \
    -o "${CERT_TMP}"; then
    echo "--> Restoring TLS certificate from B2"
    tar -xzf "${CERT_TMP}" -C /
else
    echo "--> Issuing new TLS certificate via Let's Encrypt"
    mkdir -p /etc/letsencrypt
    install -m 0600 -o root -g root /dev/null /etc/letsencrypt/do-credentials.ini
    printf 'dns_digitalocean_token = %s\n' "${DO_API_TOKEN}" \
        > /etc/letsencrypt/do-credentials.ini
    certbot certonly \
        --dns-digitalocean \
        --dns-digitalocean-credentials /etc/letsencrypt/do-credentials.ini \
        --dns-digitalocean-propagation-seconds 60 \
        -d "${DOMAIN}" -d "*.${DOMAIN}" \
        --non-interactive --agree-tos -m "${CERTBOT_EMAIL}"
    tar -czf "${CERT_TMP}" -C / etc/letsencrypt
    CERT_UPLOAD=$(curl -sf \
        -H "Authorization: ${BACKUP_TOKEN}" \
        "${BACKUP_API_URL}/b2api/v2/b2_get_upload_url" \
        --data "{\"bucketId\":\"${BACKUP_BUCKET_ID}\"}")
    curl -sf \
        -H "Authorization: $(printf '%s' "${CERT_UPLOAD}" | jq -r .authorizationToken)" \
        -H "X-Bz-File-Name: certs/letsencrypt.tar.gz" \
        -H "Content-Type: application/gzip" \
        -H "Content-Length: $(stat -c%s "${CERT_TMP}")" \
        -H "X-Bz-Content-Sha1: $(sha1sum "${CERT_TMP}" | cut -d' ' -f1)" \
        --data-binary "@${CERT_TMP}" \
        "$(printf '%s' "${CERT_UPLOAD}" | jq -r .uploadUrl)" > /dev/null
    echo "--> TLS certificate backed up to B2"
fi
rm -f "${CERT_TMP}"

# The server reads the cert and key as systemd credentials (LoadCredential),
# so /etc/letsencrypt stays root-only. Every plugin runs as its own OS user,
# so world-readable keys would hand the TLS private key to each of them.
chmod -R o-rwx /etc/letsencrypt/live /etc/letsencrypt/archive
mkdir -p /etc/systemd/system/omni.service.d
cat > /etc/systemd/system/omni.service.d/tls.conf <<EOF
[Service]
LoadCredential=tls-cert:/etc/letsencrypt/live/${DOMAIN}/fullchain.pem
LoadCredential=tls-key:/etc/letsencrypt/live/${DOMAIN}/privkey.pem
EOF
systemctl daemon-reload

systemctl enable --now certbot-renew.timer

# Certbot deploy hook: re-upload /etc/letsencrypt to B2 after each renewal
# so future provisions skip the DNS-01 challenge. Keys stay in b2-backup.env;
# the bucket is config, not a secret, so the hook reads it from
# /etc/omni/backup.ini (falling back to the checked-in default).
install -m 0600 -o root -g root /dev/null /etc/letsencrypt/b2-backup.env
cat > /etc/letsencrypt/b2-backup.env <<EOF
B2_BACKUP_KEY_ID=${B2_BACKUP_KEY_ID}
B2_BACKUP_APP_KEY=${B2_BACKUP_APP_KEY}
EOF
mkdir -p /etc/letsencrypt/renewal-hooks/deploy
install -m 0700 -o root -g root /dev/null \
    /etc/letsencrypt/renewal-hooks/deploy/upload-to-b2.sh
cat > /etc/letsencrypt/renewal-hooks/deploy/upload-to-b2.sh <<'HOOK'
#!/bin/bash
set -euo pipefail
# The server holds a copy of the certificate taken at start (LoadCredential).
systemctl try-restart omni.service || true
. /etc/letsencrypt/b2-backup.env
# Bucket is config, not a secret: read it from backup.ini, falling back to
# the checked-in default when the ini is absent.
BUCKET=$(sed -n 's/^B2_BACKUP_BUCKET[[:space:]]*=[[:space:]]*//p' /etc/omni/backup.ini 2>/dev/null | tail -n 1 | tr -d "\"'" | xargs || true)
[ -n "${BUCKET:-}" ] || BUCKET="codega-backup"
AUTH=$(curl -sf -u "${B2_BACKUP_KEY_ID}:${B2_BACKUP_APP_KEY}" \
    https://api.backblazeb2.com/b2api/v2/b2_authorize_account)
API_URL=$(printf '%s' "${AUTH}" | jq -r .apiUrl)
TOKEN=$(printf '%s'   "${AUTH}" | jq -r .authorizationToken)
ACCOUNT=$(printf '%s' "${AUTH}" | jq -r .accountId)
BUCKET_ID=$(curl -sf \
    -H "Authorization: ${TOKEN}" \
    "${API_URL}/b2api/v2/b2_list_buckets" \
    --data "{\"accountId\":\"${ACCOUNT}\",\"bucketName\":\"${BUCKET}\"}" \
    | jq -r '.buckets[0].bucketId')
UPLOAD=$(curl -sf \
    -H "Authorization: ${TOKEN}" \
    "${API_URL}/b2api/v2/b2_get_upload_url" \
    --data "{\"bucketId\":\"${BUCKET_ID}\"}")
TMP=$(mktemp)
tar -czf "${TMP}" -C / etc/letsencrypt
curl -sf \
    -H "Authorization: $(printf '%s' "${UPLOAD}" | jq -r .authorizationToken)" \
    -H "X-Bz-File-Name: certs/letsencrypt.tar.gz" \
    -H "Content-Type: application/gzip" \
    -H "Content-Length: $(stat -c%s "${TMP}")" \
    -H "X-Bz-Content-Sha1: $(sha1sum "${TMP}" | cut -d' ' -f1)" \
    --data-binary "@${TMP}" \
    "$(printf '%s' "${UPLOAD}" | jq -r .uploadUrl)" > /dev/null
rm -f "${TMP}"
HOOK

# PostgreSQL 18 (PGDG layout). A box still on the distro PostgreSQL 16 is
# upgraded per docs/kb/deployment.md ("Upgrading a box from the distro
# PostgreSQL 16"), never initdb'd beside: refuse when the old data dir is
# populated. (The old dir is derived, not spelled out, so the pre-PGDG layout
# stays out of the tree.)
PGDATA=/var/lib/pgsql/18/data
LEGACY_PGDATA="$(dirname "$(dirname "${PGDATA}")")/data"
if [ ! -f "${PGDATA}/PG_VERSION" ]; then
    if [ -f "${LEGACY_PGDATA}/PG_VERSION" ]; then
        die "distro PostgreSQL 16 data dir is populated with no PostgreSQL 18 cluster — upgrade first (docs/kb/deployment.md)"
    fi
    /usr/pgsql-18/bin/postgresql-18-setup --initdb
fi

# TimescaleDB — required by the schema's `series` tables (PluginHealth).
# It comes from Timescale's repo (installed above), built for the PGDG
# layout — no source build. This is the Community/TSL build, NOT -DAPACHE_ONLY:
# retention policies (`@retain` → add_retention_policy) are TSL-licensed and
# absent from the Apache-only edition.
# Timescale refuses CREATE EXTENSION unless preloaded; must be set
# before the server starts (cluster-wide, one restart covers it).
PGCONF="${PGDATA}/postgresql.conf"
if ! grep -q "^shared_preload_libraries.*timescaledb" "${PGCONF}"; then
    echo "shared_preload_libraries = 'timescaledb'" >> "${PGCONF}"
fi

HBA="${PGDATA}/pg_hba.conf"
for role in omni-search omni-app postgres; do
    if ! grep -q "^local.*${role}.*peer" "${HBA}"; then
        sed -i "1s/^/local   all             ${role}$(printf '%*s' $((40 - ${#role})) '')peer\n/" "${HBA}"
    fi
done
systemctl enable postgresql-18
systemctl restart postgresql-18 || { journalctl -u postgresql-18 --no-pager -n 20 >&2; die "postgresql-18 failed to start — see logs above"; }

# B2 auth
AUTH=$(curl -sf -u "${B2_DEPLOY_KEY_ID}:${B2_DEPLOY_APP_KEY}" \
    https://api.backblazeb2.com/b2api/v2/b2_authorize_account) \
    || die "B2 auth request failed — check network and B2_DEPLOY_KEY_ID/B2_DEPLOY_APP_KEY"
API_URL=$(printf '%s' "${AUTH}"    | jq -r .apiUrl)
DL_URL=$(printf '%s'  "${AUTH}"    | jq -r .downloadUrl)
AUTH_TOKEN=$(printf '%s' "${AUTH}" | jq -r .authorizationToken)
ACCOUNT_ID=$(printf '%s' "${AUTH}" | jq -r .accountId)
if [ -z "${AUTH_TOKEN}" ] || [ "${AUTH_TOKEN}" = "null" ]; then
    die "B2 auth succeeded but returned no token — credentials may be wrong or revoked"
fi

BUCKET_ID=$(curl -sf \
    -H "Authorization: ${AUTH_TOKEN}" \
    "${API_URL}/b2api/v2/b2_list_buckets" \
    --data "{\"accountId\":\"${ACCOUNT_ID}\",\"bucketName\":\"${B2_DEPLOY_BUCKET}\"}" \
    | jq -r '.buckets[0].bucketId')
if [ -z "${BUCKET_ID}" ] || [ "${BUCKET_ID}" = "null" ]; then
    die "Bucket '${B2_DEPLOY_BUCKET}' not found — check B2_DEPLOY_BUCKET and key permissions"
fi

# Look up filenames (fast sequential API calls) then download all in parallel.
mkdir -p /var/cache/omni-rpms
declare -A RPM_FILES
declare -A DL_PIDS

for pkg in omni omni-git-plugin omni-wiki-plugin omni-search-plugin omni-backup; do
    echo "--> Listing B2 files for ${pkg}"
    LIST_RESP=$(curl -sf \
        -H "Authorization: ${AUTH_TOKEN}" \
        "${API_URL}/b2api/v2/b2_list_file_names" \
        --data "{\"bucketId\":\"${BUCKET_ID}\",\"prefix\":\"${pkg}-\",\"maxFileCount\":100}") \
        || die "B2 list_file_names failed for '${pkg}' (curl exit $?)"
    FILENAME=$(printf '%s' "${LIST_RESP}" \
        | jq -r --arg p "${pkg}-" '[.files[] | select(.fileName | (test("^" + $p + "[0-9]") and endswith(".rpm")))] | sort_by(.uploadTimestamp) | last | .fileName') \
        || die "jq failed parsing B2 response for '${pkg}'"
    if [ -z "${FILENAME}" ] || [ "${FILENAME}" = "null" ]; then
        die "No RPM found in B2 for '${pkg}' -- build and upload it first (see build-rpm.sh)"
    fi
    RPM_FILES[$pkg]="/var/cache/omni-rpms/${FILENAME}"
    echo "--> Queuing download: ${FILENAME}"
    curl -sf \
        -H "Authorization: ${AUTH_TOKEN}" \
        "${DL_URL}/file/${B2_DEPLOY_BUCKET}/${FILENAME}" \
        -o "${RPM_FILES[$pkg]}" &
    DL_PIDS[$pkg]=$!
done

# Phase 1: install omni as soon as its RPM lands and start it immediately.
# Plugins can catch up in the background — omni serves without them.
wait "${DL_PIDS[omni]}"
echo "--> Installing omni"
dnf install -y "${RPM_FILES[omni]}"

# Production omni.ini. The RPM ships a dev-default config whose paths are
# relative (OMNI_SCHEMA_DIR=schema), which only resolves when omni is run from
# the repo root. Under systemd the service's CWD is /, so that relative path
# misses and the server exits with "load schema". Render absolute production
# values here — the DSL is installed at /usr/share/omni/schema — overwriting
# the packaged %config. DATABASE_URL is the peer/socket DSN (omni-app OS user
# == Postgres role, no password); the RPM %post created that role + the omni DB.
install -m 0644 -o root -g root /dev/null /etc/omni/omni.ini
cat > /etc/omni/omni.ini <<EOF
PORT = 8080
DATABASE_URL = postgres:///omni?host=/var/run/postgresql&user=omni-app
OMNI_SCHEMA_DIR = /usr/share/omni/schema
# The garnish web app (served at app.${DOMAIN}); empty dir is harmless.
OMNI_WEBAPP_DIR = /usr/share/omni/webapp
TLS_CERT_FILE = /run/credentials/omni.service/tls-cert
TLS_KEY_FILE  = /run/credentials/omni.service/tls-key
HTTPS_PORT    = 443
OAUTH_REDIRECT_BASE = https://${DOMAIN}
# Post-login redirect allowlist (comma-separated prefixes). The garnish web app
# at app.${DOMAIN} redirects here after SSO, so it must be allowed; loopback
# (desktop) is always permitted and needs no entry.
OAUTH_ALLOWED_REDIRECTS = https://${DOMAIN}/, https://app.${DOMAIN}/
# File-storage bucket name — config, not a secret, so it lives here in the
# ini (read via iniconfig.Load), never in secrets.env below. The OAuth client
# id is likewise public config and lives here (matching Go ensureConfig),
# never in secrets.env.
B2_BUCKET = ${B2_FILES_BUCKET}
GOOGLE_OAUTH_CLIENT_ID = ${GOOGLE_OAUTH_CLIENT_ID}
# Who may auto-create an account on first sign-in lives in the DB (SignupRules,
# per-group, deny-overrides) — seed with: omni signup-rule add --domain ... --effect ...
EOF

install -m 0400 -o root -g root /dev/null /etc/omni/secrets.env
# Secrets only: B2_BUCKET and GOOGLE_OAUTH_CLIENT_ID are config and live in
# omni.ini above, never here.
cat > /etc/omni/secrets.env <<EOF
JWT_SECRET=${JWT_SECRET}
B2_KEY_ID=${B2_FILES_KEY_ID}
B2_APP_KEY=${B2_FILES_APP_KEY}
GOOGLE_OAUTH_CLIENT_SECRET=${GOOGLE_OAUTH_CLIENT_SECRET}
EOF

systemctl daemon-reload
systemctl start omni.service
echo "--> omni server is starting"

# Wait for omni to finish schema migration before seeding.
for i in $(seq 1 30); do
    if curl -sf --max-time 2 http://localhost:8080/health/backup >/dev/null 2>&1; then break; fi
    sleep 2
done

# Seed the signup rule so the admin account can sign in via Google SSO and
# automatically receives the system_admin role. The rule matches anyone on the
# admin's email domain — for a single-tenant install that's the operator's own
# domain. This is idempotent — re-running is safe.
# Pass DATABASE_URL explicitly: sudo -u omni-app does not inherit systemd's env.
_admin_domain="${ADMIN_EMAIL#*@}"
sudo -u omni-app DATABASE_URL=postgres:///omni /usr/bin/omni signup-rule add \
    --domain "${_admin_domain}" --effect allow --group system --role system_admin \
    || echo "WARNING: signup-rule add failed — seed manually: DATABASE_URL=postgres:///omni omni signup-rule add --domain ${_admin_domain} --effect allow --group system --role system_admin"

# Reap the plugin/backup downloads HERE, in the main shell — they were forked
# as children of this shell, and the Phase 2 subshell below can't wait on
# another shell's children (that produced "wait: pid N is not a child of this
# shell", which under set -e aborted Phase 2 entirely, so plugins never
# installed). The downloads are quick; only the slow install + security upgrade
# is handed to the detached subshell so cloud-init still returns promptly.
wait "${DL_PIDS[omni-backup]}" "${DL_PIDS[omni-git-plugin]}" \
     "${DL_PIDS[omni-wiki-plugin]}" "${DL_PIDS[omni-search-plugin]}"

# Phase 2: install plugins + backup agent + security updates in the background.
# Output goes to /var/log/omni-provision-bg.log so it doesn't block the script.
{
    echo "--> Installing plugins and backup agent"
    dnf install -y \
        "${RPM_FILES[omni-backup]}" \
        "${RPM_FILES[omni-git-plugin]}" \
        "${RPM_FILES[omni-wiki-plugin]}" \
        "${RPM_FILES[omni-search-plugin]}"

    # Production git-plugin.ini. The packaged default has GIT_REPO_DIR=./.garnish-git
    # (relative, fine for dev). Prod needs the absolute cache path and no SSH key
    # by default (operators add a deploy key drop-in if they need SSH auth).
    install -m 0644 -o root -g root /dev/null /etc/omni/git-plugin.ini
    cat > /etc/omni/git-plugin.ini <<EOF2
OMNI_ENDPOINT = http://localhost:8080/query
GIT_REPO_DIR = /var/cache/omni-git
GIT_PULL_INTERVAL = 5m
GIT_DRAFT_PREFIX = garnish-draft
EOF2

    install -m 0400 -o root -g root /dev/null /etc/omni/backup.env
    # The bucket is config and lives in backup.ini (checked-in default); the
    # B2_BACKUP_BUCKET line below is kept only as a transitional override for
    # old readers that still check the environment.
    cat > /etc/omni/backup.env <<EOF2
B2_BACKUP_KEY_ID=${B2_BACKUP_KEY_ID}
B2_BACKUP_APPLICATION_KEY=${B2_BACKUP_APP_KEY}
B2_BACKUP_BUCKET=${B2_BACKUP_BUCKET}
EOF2

    systemctl daemon-reload
    systemctl start omni.target
    systemctl disable --now omni-backup

    echo "--> Configuring automatic security updates"
    dnf install -y dnf-automatic
    cat > /etc/dnf/automatic.conf <<'DCONF'
[commands]
upgrade_type = security
apply_updates = yes
download_updates = yes

[emitters]
emit_via = stdio

[base]
debuglevel = 1
DCONF
    systemctl enable --now dnf-automatic-install.timer
    dnf upgrade -y --security
    echo "--> Background provisioning complete"

} >> /var/log/omni-provision-bg.log 2>&1 &

echo ""
echo "omni stack provisioned."
echo "  omni:    starting now"
echo "  plugins: installing in background"
echo ""
echo "Monitor background progress:"
echo "  tail -f /var/log/omni-provision-bg.log"
echo ""
echo "Check status:"
echo "  systemctl status omni.service"
echo "  journalctl -fu omni"
