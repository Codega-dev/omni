%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni
Version:        %{version}
Release:        %{release}
Summary:        Omni GraphQL server
License:        BSD-3-Clause
BuildArch:      x86_64

# Source0: vendored source snapshot, created by build-rpm.sh.
Source0:        omni-%{version}.tar.gz

BuildRequires:  golang >= 1.27

# Everything `omni deploy` needs on a bare box. omni-release carries the dnf
# repositories (omni, PGDG, TimescaleDB, Doppler, EPEL) these come from, and PGDG
# wins over AppStream's own postgresql18-* there.
Requires:       omni-release
Requires:       omni-backup
Requires:       postgresql18-server
Requires:       postgresql18-contrib
Requires:       timescaledb-2-postgresql-18 >= 2.32.0
Requires:       timescaledb-2-loader-postgresql-18 >= 2.32.0
Requires:       pgvector_18 >= 0.8.0
Requires:       certbot
Requires:       python3-certbot-dns-digitalocean
Requires:       doppler
Requires:       firewalld
Requires:       nftables
Requires:       dnf-automatic
Requires:       systemd

%description
omni is an IR-driven GraphQL server. It loads a schema DSL at startup, builds
a graphql.Schema, and serves queries, mutations, and subscriptions without
compile-time codegen for user tables. Schema changes flow in over HTTP
(POST /schema/apply) and are hot-reloaded without a restart.

On first boot the server provisions itself: creates Postgres roles and the
database (via POSTGRES_ADMIN_URL), migrates the schema, seeds auth tables,
and issues plugin API keys. All idempotent.

%prep
%setup -q -n omni-%{version}

%build
export CGO_ENABLED=0
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
go build -trimpath -ldflags="-s -w" \
    -o %{_builddir}/omni \
    ./cmd/omni/

%install
# Binary
install -D -m 0755 %{_builddir}/omni \
    %{buildroot}%{_bindir}/omni

# Schema DSL files (seed; DB is authoritative after first boot)
install -d %{buildroot}%{_datadir}/omni/schema
install -m 0644 schema/*.dsl \
    %{buildroot}%{_datadir}/omni/schema/

# Plugin roster drop-in dir. Empty here — plugin packages populate it; the
# server upserts whatever it finds into the plugins roster on boot.
install -d %{buildroot}%{_datadir}/omni/plugins.d

# Web app directory (OMNI_WEBAPP_DIR). Empty here: the package ships no app,
# and whatever is put in it on a server is not package-owned.
install -d %{buildroot}%{_datadir}/omni/webapp

# systemd units
install -D -m 0644 packaging/omni.service \
    %{buildroot}%{_unitdir}/omni.service

# Shared resource slice for the server and every plugin. It lives here, in the
# base package, because a co-located install always has it. A plugin installed
# on its own host without omni still gets its per-unit MemoryHigh/MemoryMax —
# systemd just creates omni.slice implicitly and uncapped, which is correct:
# there is no aggregate to cap when the service is the only one there.
install -D -m 0644 packaging/omni.slice \
    %{buildroot}%{_unitdir}/omni.slice
install -D -m 0644 packaging/omni.target \
    %{buildroot}%{_unitdir}/omni.target
install -D -m 0644 packaging/omni-provision.service \
    %{buildroot}%{_unitdir}/omni-provision.service
# Closes the cloud metadata address to every user but root (the droplet's user
# data, which holds the Doppler token, is readable there). `omni deploy`
# enables and starts it before anything else.
install -D -m 0644 packaging/omni-metadata-guard.service \
    %{buildroot}%{_unitdir}/omni-metadata-guard.service
install -D -m 0644 packaging/omni-metadata-guard.nft \
    %{buildroot}%{_datadir}/omni/metadata-guard.nft
# Runtime plugin convergence: the server drops a trigger file on every
# plugins-page toggle and this path unit runs `omni converge-plugins`
# (start enabled, stop disabled) as root — provision stays the
# install-time (RPM) converger, this is the toggle-time one.
install -D -m 0644 packaging/omni-converge.service \
    %{buildroot}%{_unitdir}/omni-converge.service
install -D -m 0644 packaging/omni-converge.path \
    %{buildroot}%{_unitdir}/omni-converge.path
# Automatic updates: the timer upgrades the omni packages every hour. `omni
# deploy` enables it; installing the package alone does not.
install -D -m 0644 packaging/omni-update.service \
    %{buildroot}%{_unitdir}/omni-update.service
install -D -m 0644 packaging/omni-update.timer \
    %{buildroot}%{_unitdir}/omni-update.timer

# sysusers / tmpfiles
install -D -m 0644 packaging/sysusers.d/omni.conf \
    %{buildroot}%{_sysusersdir}/omni.conf
install -D -m 0644 packaging/tmpfiles.d/codegen.conf \
    %{buildroot}%{_tmpfilesdir}/omni.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/omni.ini \
    %{buildroot}%{_sysconfdir}/omni/omni.ini

# The dnf repository definitions and keys ship in omni-release.


%pre
# Create service user before files are unpacked so chown works.
systemd-sysusers --replace=%{_sysusersdir}/omni.conf - <<'EOF'
u omni-app - "Omni GraphQL server" /var/lib/omni /sbin/nologin
EOF

%post
systemd-tmpfiles --create %{_tmpfilesdir}/omni.conf || :
# The server applies a schema file only when it is newer than the schema it has
# recorded, and rpm gives every file the build day's midnight as its time. What
# counts here is when the file reached this box.
touch -c %{_datadir}/omni/schema/*.dsl || :

# Create the omni-app Postgres role and database. Idempotent — safe to run
# on an already-initialised cluster. Skipped if PostgreSQL is not running.
# Binaries come from PGDG (postgresql18-server): the runuser login shell's
# PATH does not include /usr/pgsql-18/bin, so use full paths.
PGBIN=/usr/pgsql-18/bin
if "${PGBIN}/pg_isready" -q 2>/dev/null; then
    runuser -l postgres -c "${PGBIN}/psql -w -v ON_ERROR_STOP=0 -q postgres" <<'PGSQL' || :
DO $$ BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'omni-app') THEN
        CREATE ROLE "omni-app" LOGIN;
    END IF;
END $$;
SELECT 'CREATE DATABASE omni OWNER "omni-app"'
    WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'omni') \gexec
PGSQL
    runuser -l postgres -c "${PGBIN}/psql -w -q omni -c 'CREATE EXTENSION IF NOT EXISTS ltree'" 2>/dev/null || :
    # timescaledb backs the schema's series tables; the TimescaleDB repo build
    # of the extension ships with the server packages and
    # shared_preload_libraries is set by omni provision. Superuser creates it here
    # so the server's own ensureExtensions call is a no-op. Tolerates
    # absence (pre-timescale boxes) — the /schema/apply path retries.
    runuser -l postgres -c "${PGBIN}/psql -w -q omni -c 'CREATE EXTENSION IF NOT EXISTS timescaledb'" 2>/dev/null || :

    # Allow the service OS user to connect via Unix socket without a password.
    # Idempotent — only adds the line if not already present.
    HBA=/var/lib/pgsql/18/data/pg_hba.conf
    if [ -f "${HBA}" ] && ! grep -q "^local.*omni-app.*peer" "${HBA}"; then
        sed -i '1s/^/local   all             omni-app                                peer\n/' "${HBA}"
        systemctl reload postgresql-18 2>/dev/null || :
    fi
fi

systemctl daemon-reload || :

case "${1:-1}" in
1)
    systemctl enable omni.target >/dev/null 2>&1 || :
    systemctl enable omni-converge.path >/dev/null 2>&1 || :
    cat <<'EOF'

omni installed. To make this box a running server for your domain:

  omni deploy <domain>

It asks for the Doppler token (or reads /etc/omni/doppler.token), closes the
cloud metadata address to every user but root, sets up DNS and the firewall,
starts the stack, and prints what to do next.

EOF
    ;;
esac

%preun
case "${1:-0}" in
0)
    systemctl disable --now omni.target omni-provision.service omni.service omni-converge.path omni-converge.service omni-update.timer omni-metadata-guard.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%posttrans
# An upgrade takes effect by itself: restart the service if it is running.
# --no-block, so a slow start never holds up the dnf transaction.
systemctl --no-block try-restart omni.service >/dev/null 2>&1 || :

%files
%{_bindir}/omni
%{_datadir}/omni/schema/
%dir %{_datadir}/omni/webapp
# Owned here, populated by plugin packages: each installs a <name>.json roster
# drop-in the server upserts on boot. Owning the directory in the base package
# keeps it out of "unowned directory" territory when a plugin RPM drops a file in.
%dir %{_datadir}/omni/plugins.d
%{_unitdir}/omni.service
%{_unitdir}/omni.slice
%{_unitdir}/omni.target
%{_unitdir}/omni-provision.service
%{_unitdir}/omni-metadata-guard.service
%{_datadir}/omni/metadata-guard.nft
%{_unitdir}/omni-converge.service
%{_unitdir}/omni-converge.path
%{_unitdir}/omni-update.service
%{_unitdir}/omni-update.timer
%{_sysusersdir}/omni.conf
%{_tmpfilesdir}/omni.conf
%dir %{_sysconfdir}/omni
%config(noreplace) %{_sysconfdir}/omni/omni.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
