%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni-backup
Version:        %{version}
Release:        %{release}
Summary:        GFS backup agent for the omni stack (pg_dump to Backblaze B2)
License:        BSD-3-Clause
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-rpm.sh).
Source0:        omni-backup-%{version}.tar.gz

BuildRequires:  golang >= 1.27

Requires:       systemd
# postgresql18 (PGDG client) provides pg_dump, pg_restore, and psql.
# PGDG 18 is required for --compress=zstd support in pg_dump.
Requires:       postgresql18
# pgBackRest archives WAL and takes base backups to the S3-compatible
# B2 repository (see docs/kb/backup-and-recovery.md).
Requires:       pgbackrest
# A restore may need the files of an older TimescaleDB package.
Requires:       dnf-plugins-core
Requires:       cpio

%description
omni-backup is a long-running GFS (Grandfather-Father-Son) backup daemon for
the omni stack. On startup it checks Backblaze B2 for a database backup newer
than the local state and, if found, restores the PostgreSQL database before
signalling systemd READY=1 — so dependent services see a consistent database.

It then enters a timed loop that produces snapshots at six tiers:
  5-minute   kept 1 hour
  hourly     kept 24 hours
  daily      kept 7 days
  weekly     kept 28 days
  monthly    kept 1 year (365 days)
  yearly     kept 7 years

Config files (SSH keys, deploy credentials) are registered by dropping a .conf
file in /etc/omni-backup/paths.d/; each line is an absolute local path. Files
are uploaded when their mtime changes and restored to disk on startup.

%prep
%setup -q -n omni-backup-%{version}

%build
export CGO_ENABLED=0
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
go build -trimpath -ldflags="-s -w" \
    -o %{_builddir}/omni-backup \
    ./cmd/omni-backup/

%install
# Binary
install -D -m 0755 %{_builddir}/omni-backup \
    %{buildroot}%{_bindir}/omni-backup

# systemd unit
install -D -m 0644 packaging/omni-backup.service \
    %{buildroot}%{_unitdir}/omni-backup.service

# tmpfiles (state dir + paths.d drop-in dir)
install -D -m 0644 packaging/tmpfiles.d/omni-backup.conf \
    %{buildroot}%{_tmpfilesdir}/omni-backup.conf

# Default non-secret config (%config noreplace: admin edits survive upgrades).
# The daemon reads /etc/omni/backup.ini first, configs/backup.ini as dev fallback.
install -D -m 0644 configs/backup.ini \
    %{buildroot}%{_sysconfdir}/omni/backup.ini

%post
systemd-tmpfiles --create %{_tmpfilesdir}/omni-backup.conf || :
systemctl daemon-reload || :

case "${1:-1}" in
1)
    # Not enabled here — omni-provision starts omni-backup (restore + backups) on boot.
    cat <<'EOF'

omni-backup installed.

Write B2 credentials to /etc/omni/backup.env (root:root 0600) before starting. The agent reads it
directly; it is never loaded into the environment.
The bucket is config, not a secret: it lives in /etc/omni/backup.ini
(B2_BACKUP_BUCKET, default codega-backup), not in the env file:

  install -m 0600 -o root -g root /dev/null /etc/omni/backup.env
  cat > /etc/omni/backup.env <<'CONF'
  B2_BACKUP_KEY_ID=...
  B2_BACKUP_APPLICATION_KEY=...
  CONF

On first boot the agent checks B2 for an existing backup. If one exists it
restores the database before signalling READY=1, so all other omni services
wait for a consistent database state before starting.

Register config files for backup by placing a .conf in /etc/omni-backup/paths.d/:

  echo /etc/omni-git/id_ed25519 > /etc/omni-backup/paths.d/git-keys.conf

Start the stack (includes omni-backup via WantedBy=omni.target):
  systemctl start omni.target
  journalctl -fu omni-backup

EOF
    ;;
esac

%preun
case "${1:-0}" in
0)
    systemctl disable --now omni-backup.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%posttrans
# An upgrade takes effect by itself: restart the service if it is running.
# --no-block, so a slow start never holds up the dnf transaction.
systemctl --no-block try-restart omni-backup.service >/dev/null 2>&1 || :

%files
%{_bindir}/omni-backup
%{_unitdir}/omni-backup.service
%{_tmpfilesdir}/omni-backup.conf
%config(noreplace) %{_sysconfdir}/omni/backup.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
