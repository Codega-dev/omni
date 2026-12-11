%global debug_package %{nil}

Name:           omni
Version:        %{version}
Release:        %{release}
Summary:        Omni GraphQL server
License:        Proprietary
BuildArch:      x86_64

# Source0: vendored source snapshot (+ webapp for the server), created by build-rpm.sh.
Source0:        omni-%{version}.tar.gz
# NOTE: packaging/omni.repo and packaging/RPM-GPG-KEY-omni come from the
# vendored tarball (Source0) like the other packaging/* files — no separate
# Source lines needed. See packaging/REPO.md.

BuildRequires:  golang >= 1.21

Requires:       postgresql18-server
Requires:       postgresql18-contrib
Requires:       timescaledb-2-postgresql-18 >= 2.32.0
Requires:       timescaledb-2-loader-postgresql-18 >= 2.32.0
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

# Web app (the garnish designer compiled to WebAssembly: index.html +
# garnish.<hash>.wasm + its Brotli .wasm.br + wasm_exec.js). Populate webapp/
# from the garnish build before rpmbuild — build-rpm.sh does this. OMNI_WEBAPP_DIR
# points the server at the installed dir.
#
# Install only the web runtime files — NOT the repo's webapp/.gitignore or
# README.md, which are dev-tree artifacts that have no business in the package.
# Plugin roster drop-in dir. Empty here — plugin packages populate it; the
# server upserts whatever it finds into the plugins roster on boot.
install -d %{buildroot}%{_datadir}/omni/plugins.d

install -d %{buildroot}%{_datadir}/omni/webapp
if ls webapp/*.wasm >/dev/null 2>&1; then
    install -m 0644 webapp/index.html webapp/wasm_exec.js webapp/*.wasm \
        %{buildroot}%{_datadir}/omni/webapp/
    if ls webapp/*.wasm.br >/dev/null 2>&1; then
        install -m 0644 webapp/*.wasm.br %{buildroot}%{_datadir}/omni/webapp/
    fi
fi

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
# Runtime plugin convergence: the server drops a trigger file on every
# plugins-page toggle and this path unit runs `omni converge-plugins`
# (start enabled, stop disabled) as root — provision stays the
# install-time (RPM) converger, this is the toggle-time one.
install -D -m 0644 packaging/omni-converge.service \
    %{buildroot}%{_unitdir}/omni-converge.service
install -D -m 0644 packaging/omni-converge.path \
    %{buildroot}%{_unitdir}/omni-converge.path

# sysusers / tmpfiles
install -D -m 0644 packaging/sysusers.d/omni.conf \
    %{buildroot}%{_sysusersdir}/omni.conf
install -D -m 0644 packaging/tmpfiles.d/codegen.conf \
    %{buildroot}%{_tmpfilesdir}/omni.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/omni.ini \
    %{buildroot}%{_sysconfdir}/omni/omni.ini

# dnf repo for plugin packages: open B2 bucket, no repo daemon anywhere —
# see packaging/REPO.md. Installed world-readable (no credentials).
# The GPG public key ships alongside so clients verify signatures (gpgcheck=1).
install -D -m 0644 packaging/omni.repo \
    %{buildroot}%{_sysconfdir}/yum.repos.d/omni.repo
install -D -m 0644 packaging/RPM-GPG-KEY-omni \
    %{buildroot}%{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni


%pre
# Create service user before files are unpacked so chown works.
systemd-sysusers --replace=%{_sysusersdir}/omni.conf - <<'EOF'
u omni-app - "Omni GraphQL server" /var/lib/omni /sbin/nologin
EOF

%post
systemd-tmpfiles --create %{_tmpfilesdir}/omni.conf || :
rpm --import %{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni 2>/dev/null || :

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

omni installed.

This appliance self-provisions: omni-provision.service (pulled in by omni.target)
brings up Postgres, restores the database if empty, starts the server, and
converges the plugin roster — all on boot. It needs one secret; the real ones
(B2 keys, OAuth client secret) are pulled from Doppler at runtime, and the JWT
signing key is generated and stored in the DB:

  install -m 0600 /dev/null /etc/omni/doppler.token
  printf 'dp.st....\n' > /etc/omni/doppler.token   # scoped service token (file only, never the environment)

Which plugins run is the `plugins` table in the database, not this package set.

Start the stack:
  systemctl daemon-reload
  systemctl start omni.target

If PostgreSQL was not running during install, create the role/db first:
  sudo -u postgres createuser --login omni-app
  sudo -u postgres createdb --owner=omni-app omni
  sudo -u omni-app psql omni -c 'CREATE EXTENSION IF NOT EXISTS ltree'

EOF
    ;;
2)
    cat <<'EOF'

omni upgraded. Restart the service to pick up the new binary:
  systemctl restart omni.service

EOF
    ;;
esac

%preun
case "${1:-0}" in
0)
    systemctl disable --now omni.target omni-provision.service omni.service omni-converge.path omni-converge.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%files
%{_bindir}/omni
%{_datadir}/omni/schema/
%{_datadir}/omni/webapp/
# Owned here, populated by plugin packages: each installs a <name>.json roster
# drop-in the server upserts on boot. Owning the directory in the base package
# keeps it out of "unowned directory" territory when a plugin RPM drops a file in.
%dir %{_datadir}/omni/plugins.d
%{_unitdir}/omni.service
%{_unitdir}/omni.slice
%{_unitdir}/omni.target
%{_unitdir}/omni-provision.service
%{_unitdir}/omni-converge.service
%{_unitdir}/omni-converge.path
%{_sysusersdir}/omni.conf
%{_tmpfilesdir}/omni.conf
%dir %{_sysconfdir}/omni
%config(noreplace) %{_sysconfdir}/omni/omni.ini
# The open repo file: noreplace so operator edits survive upgrades.
%config(noreplace) %{_sysconfdir}/yum.repos.d/omni.repo
%{_sysconfdir}/pki/rpm-gpg/RPM-GPG-KEY-omni

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
