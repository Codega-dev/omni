%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni-relay-plugin
Version:        %{version}
Release:        %{release}
Summary:        Durable execution plugin for the omni GraphQL server
License:        BSD-3-Clause
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-rpm.sh).
Source0:        omni-relay-plugin-%{version}.tar.gz

BuildRequires:  golang >= 1.27

Requires:       systemd

%description
omni-relay-plugin is the durable postponement-and-retry engine: one queue
with three triggers (delayed jobs, cron schedules, engine table-event
subscriptions), because all three are the same durability primitive
(persisted work items, at-least-once, surviving restarts). It registers
with the omni GraphQL server as an exclusive reverse-RPC plugin — exactly
one owner of timers — and invokes target handlers through the server's
/plugin/<handler> shim with its own key.

Tickets are the human interface; relay rows are the machine interface. A
durable process gets a ticket holding status, progress, ownership, and
history; relay holds attempts, backoff, and next-fire-time, linked by
ticket_id, and reports terminal state as a one-line ticket comment. The
domain plugin that created the ticket owns its semantics — relay never
defines workflow, and there is deliberately no DAG engine.

Its vocabulary (relay_jobs, relay_schedules) is proposed at registration
and approved by an operator via /schema/apply; its tables live in its own
Postgres database beside RELAY_DATABASE_URL.

%prep
%setup -q -n omni-relay-plugin-%{version}

%build
export CGO_ENABLED=0
# vendor/ is included in the source tarball; no network access needed here.
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
# The plugin is its own Go module (example.com/omni-plugin-relay, with a
# replace to the repo root), so build from inside its directory to use its
# own go.mod.
cd plugins/relay
go build -trimpath -ldflags="-s -w" \
    -o %{_builddir}/omni-relay-plugin .
cd ../..

%install
# Binary
install -D -m 0755 %{_builddir}/omni-relay-plugin \
    %{buildroot}%{_bindir}/omni-relay-plugin

# systemd unit
install -D -m 0644 packaging/omni-relay-plugin.service \
    %{buildroot}%{_unitdir}/omni-relay-plugin.service

# Roster drop-in: the server upserts this into the plugins roster on boot, so
# installing this package is all it takes for the provisioner to converge it.
install -D -m 0644 packaging/plugins.d/relay.json \
    %{buildroot}%{_datadir}/omni/plugins.d/relay.json

# sysusers
install -D -m 0644 packaging/sysusers.d/omni-relay.conf \
    %{buildroot}%{_sysusersdir}/omni-relay.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/relay-plugin.ini \
    %{buildroot}%{_sysconfdir}/omni/relay-plugin.ini

%pre
# Create the service user before files are unpacked so chown works.
systemd-sysusers --replace=%{_sysusersdir}/omni-relay.conf - <<'EOF'
u omni-relay - "Omni relay (durable execution) plugin" /var/lib/omni-relay /sbin/nologin
EOF

%post
# The plugin saves its own settings from the Plugins page, so its service
# user owns the file. Every install and upgrade: rpm unpacks it as root.
chown omni-relay: %{_sysconfdir}/omni/relay-plugin.ini || :
# Create the Postgres role and database. Idempotent — safe on an
# already-initialised cluster. Skipped if PostgreSQL is not running.
# Binaries come from PGDG: the runuser login shell's PATH does not include
# /usr/pgsql-18/bin, so use full paths.
PGBIN=/usr/pgsql-18/bin
if "${PGBIN}/pg_isready" -q 2>/dev/null; then
    runuser -l postgres -c "${PGBIN}/psql -w -v ON_ERROR_STOP=0 -q postgres" <<'PGSQL' || :
DO $$ BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'omni-relay') THEN
        CREATE ROLE "omni-relay" LOGIN CREATEDB;
    END IF;
END $$;
SELECT 'CREATE DATABASE omni_relay OWNER "omni-relay"'
    WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'omni_relay') \gexec
PGSQL

    HBA=/var/lib/pgsql/18/data/pg_hba.conf
    if [ -f "${HBA}" ] && ! grep -q "^local.*omni-relay.*peer" "${HBA}"; then
        sed -i '1s/^/local   all             omni-relay                             peer\n/' "${HBA}"
        systemctl reload postgresql-18 2>/dev/null || :
    fi
fi

systemctl daemon-reload || :

case "${1:-1}" in
1)
    # Not enabled here — omni-provision starts this unit per the plugins roster.
    cat <<'EOF'

omni-relay-plugin installed.

No API key to inject: the plugin bootstraps over the peer-checked socket at /run/omni/bootstrap.sock at startup.
It runs as omni-relay so the server issues it only its own relay-plugin key.
Any other secret (RELAY_DATABASE_URL) goes in a systemd drop-in:

  mkdir -p /etc/systemd/system/omni-relay-plugin.service.d
  cat > /etc/systemd/system/omni-relay-plugin.service.d/secrets.conf <<'CONF'
  [Service]
  Environment=RELAY_DATABASE_URL=postgres://omni-relay:secret@localhost/omni_relay
  CONF
  chmod 600 /etc/systemd/system/omni-relay-plugin.service.d/secrets.conf
  systemctl daemon-reload && systemctl start omni-relay-plugin.service

The Postgres role and database are created automatically during install.
If PostgreSQL was not running during install:
  sudo -u postgres createuser --login --createdb omni-relay
  sudo -u postgres createdb --owner=omni-relay omni_relay

After install, approve the vocabulary proposal (first real user of the
propose/approve path):

  POST /schema/apply {"fragment": "relay", ...}

Until then the server reports the plugin needs-schema, by design.

Callers reach it through the server:

  POST /plugin/relay.jobs.enqueue  {"handler": "billing.dunning.retry", "key": "inv-123"}
    -> {"job_id": "...", "deduped": false}

EOF
    ;;
esac

%preun
case "${1:-0}" in
0)
    # Full uninstall (not upgrade): stop and disable before files are removed.
    systemctl disable --now omni-relay-plugin.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%posttrans
# An upgrade takes effect by itself: restart the service if it is running.
# --no-block, so a slow start never holds up the dnf transaction.
systemctl --no-block try-restart omni-relay-plugin.service >/dev/null 2>&1 || :

%files
%{_bindir}/omni-relay-plugin
%{_datadir}/omni/plugins.d/relay.json
%{_unitdir}/omni-relay-plugin.service
%{_sysusersdir}/omni-relay.conf
%config(noreplace) %{_sysconfdir}/omni/relay-plugin.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
