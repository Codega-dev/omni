#!/usr/bin/env bash
# cloud-init.sh — first-boot bootstrap for an omni box. create-vm.sh substitutes
# ${DOPPLER_TOKEN} and passes this as cloud-init user-data when building a golden
# image from a bare Rocky OS.
#
# Its ONLY job is to prepare the OS and install the omni RPM. Everything else —
# secrets, Postgres init, DB restore, TLS issuance, the server, and the plugin
# roster — is done by `omni provision` (shipped inside that RPM, run by
# omni-provision.service). This replaces the ~360-line provision.sh that baked
# ~18 secrets into cloud-init via envsubst.
#
# The one injected secret is DOPPLER_TOKEN; every other secret is pulled from
# Doppler at runtime.
set -euo pipefail
trap 'rc=$?; echo "FATAL: cloud-init.sh failed at line $LINENO (exit $rc)" >&2' ERR
export HOME=/root

# --- The one injected secret → where omni-provision reads it. ---
install -d -m 0755 /etc/omni
install -m 0600 /dev/null /etc/omni/doppler.token
printf '%s\n' "${DOPPLER_TOKEN}" > /etc/omni/doppler.token

# --- OS packages (baked into the golden image; this runs once, at build time). ---
# PostgreSQL 18 comes from PGDG (never the distro AppStream PostgreSQL): the
# PGDG repo RPM for this box's EL major, plus Timescale's repo for the
# TimescaleDB extension built against that same PGDG layout.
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
# Server, contrib and client from PGDG; TimescaleDB (+loader) from Timescale's
# repo, built for the PGDG layout; pgvector from PGDG. The schema's `series`
# tables need TimescaleDB and search needs pgvector 0.8 — neither is packaged
# for the distro PostgreSQL, so there is no source build anymore.
dnf install -y curl jq firewalld \
    postgresql18-server postgresql18-contrib postgresql18 \
    timescaledb-2-postgresql-18 timescaledb-2-loader-postgresql-18 \
    pgvector_18 \
    certbot python3-certbot-dns-digitalocean \
    dnf-automatic

# Doppler CLI — used by the RPM bootstrap below and by omni-provision at runtime.
curl -Ls https://cli.doppler.com/install.sh | sh

# --- Firewall: HTTPS + HTTP (ACME challenges / redirects). ---
systemctl enable --now firewalld
firewall-cmd --permanent --add-service=https
firewall-cmd --permanent --add-service=http
firewall-cmd --reload

# --- Automatic security updates (the "update the OS below me" root timer). ---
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

# --- Bootstrap the omni RPM from the open dnf repo. ---
# The omni repo is public with GPG verification; no credentials needed.
# The GPG key and repo file are embedded in this script so a bare
# box can install omni + omni-backup directly from dnf.
install -d -m 0755 /etc/pki/rpm-gpg
cat > /etc/pki/rpm-gpg/RPM-GPG-KEY-omni <<'OMNI_GPG_KEY_EOF'
-----BEGIN PGP PUBLIC KEY BLOCK-----

mDMEarEf1xYJKwYBBAHaRw8BAQdAE1QHc3Xo7GRA6xLJQw8MZ5mIarJWagndEHCD
3OkqAmW0FG9tbmkgPG9wc0Bjb2RlZ2EuaW8+iJMEExYKADsWIQS4lMcFK2T1Rzpk
z8j/IIKINaE8swUCarEf1wIbAwULCQgHAgIiAgYVCgkICwIEFgIDAQIeBwIXgAAK
CRD/IIKINaE8s0TxAP9WmOO+NOOkf0RQQGmNFaV8z7cDnOFdHQEd2qfKbRbiwgD7
BlUEjn6CO7bRNZoxRZs1ZJ7thqfdVz9yqiqA7rBWCgq4OARqsR/XEgorBgEEAZdV
AQUBAQdAj7Zy95duvBi2lAyinkWFvfmu5cDKB4ZgIRMxOsGuiRgDAQgHiHgEGBYK
ACAWIQS4lMcFK2T1Rzpkz8j/IIKINaE8swUCarEf1wIbDAAKCRD/IIKINaE8s18t
AQDc3jIGb3SMdDHY2KYjLsZ8PJ/BpS+bCceD0Cn3oevrxQD+LNXy5A/xWUWgAOJ2
Z4v1iSOC2tTSxSuWNIViiDMPsAk=
=Tl4e
-----END PGP PUBLIC KEY BLOCK-----
OMNI_GPG_KEY_EOF
chmod 0644 /etc/pki/rpm-gpg/RPM-GPG-KEY-omni
cat > /etc/yum.repos.d/omni.repo <<'OMNI_REPO_EOF'
# omni dnf repo (open). Installed by the omni RPM to
# /etc/yum.repos.d/omni.repo with mode 0644 — no credentials.
#
# The RPMs + repodata live in the public B2 bucket omni-rpms — no repo VM.
# Layout in the bucket:
#   el9/x86_64/*.rpm + repodata/    (Rocky 9)
#   el10/x86_64/*.rpm + repodata/   (Rocky 10)
#
# No authentication: the bucket is public. RPMs are verified by GPG
# (gpgcheck=1 with the shipped RPM-GPG-KEY-omni).
#
# $releasever stays literal — dnf expands it on the client.
[omni]
name=omni ($releasever)
baseurl=https://s3.us-east-005.backblazeb2.com/omni-rpms/el$releasever/x86_64
enabled=1
gpgcheck=1
gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-omni
skip_if_unavailable=0
OMNI_REPO_EOF
chmod 0644 /etc/yum.repos.d/omni.repo
dnf makecache --repo omni
dnf install -y omni omni-backup

# --- Hand off to omni-provision (ordered After=cloud-init.target, so the token
# written above is guaranteed present when it runs). ---
# --no-block: we are running inside cloud-final, and omni-provision waits on
# cloud-init.target, which waits on us — a blocking start would deadlock. Enable
# persists the symlink into the golden image so deploy droplets start it on boot.
systemctl daemon-reload
systemctl enable omni.target
systemctl start --no-block omni.target

echo "cloud-init.sh done — omni-provision is bringing up the stack."
echo "  journalctl -fu omni-provision"
