%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni-search-plugin
Version:        %{version}
Release:        %{release}
Summary:        Semantic search plugin for the omni GraphQL server
License:        BSD-3-Clause
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-search-rpm.sh).
Source0:        omni-search-plugin-%{version}.tar.gz
# Source1/2: ONNX model files — downloaded by build-rpm.sh from HuggingFace
# (jinaai/jina-embeddings-v2-base-code, INT8-quantized variant). Code-trained,
# 768-dim, 8192-token context; the tokenizer is byte-level BPE, so the
# tokenizer.json ships instead of a wordpiece vocab.txt.
Source1:        model_quantized.onnx
Source2:        tokenizer.json
# Source3: ONNX Runtime shared library — downloaded by build-rpm.sh from GitHub
# (https://github.com/microsoft/onnxruntime/releases, MIT license). The version
# must match the yalue/onnxruntime_go binding in plugins/search/go.mod.
Source3:        libonnxruntime.so.1.26.0

BuildRequires:  golang >= 1.27
BuildRequires:  gcc

# onnxruntime is not in standard repos — install libonnxruntime.so manually before
# starting the service. See the post-install message for instructions.
# pgvector_18 (PGDG) provides the vector extension the search index needs.
Requires:       systemd
Requires:       pgvector_18 >= 0.8.0

%description
omni-search-plugin provides hybrid semantic + keyword search across heterogeneous
content sources (wikis, tickets, documents). It registers with the omni GraphQL
server as a reverse-RPC plugin and exposes handlers for indexing, querying, and
summarising documents.

Embeddings are produced in-process using jina-embeddings-v2-base-code via
ONNX Runtime; no external embedding service is required. Dense vector search
runs in PostgreSQL with pgvector 0.8.0 or later (halfvec column, HNSW index over
its binary quantization, exact cosine re-rank); BM25 keyword search runs via
Postgres tsvector. pgvector is not installed by this package.

%prep
%setup -q -n omni-search-plugin-%{version}

%build
export CGO_ENABLED=1
# vendor/ is included in the source tarball; no network access needed here.
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
# The plugin is its own Go module (example.com/omni-plugin-search, with a
# replace to the repo root), so build from inside its directory to use its
# own go.mod + vendor/.
cd plugins/search
go build -trimpath -ldflags="-s -w" \
    -o %{_builddir}/omni-search-plugin .
cd ../..

%install
# Binary
install -D -m 0755 %{_builddir}/omni-search-plugin \
    %{buildroot}%{_bindir}/omni-search-plugin

# ONNX model files
install -D -m 0644 %{SOURCE1} \
    %{buildroot}%{_prefix}/lib/omni-search/models/model_quantized.onnx
install -D -m 0644 %{SOURCE2} \
    %{buildroot}%{_prefix}/lib/omni-search/models/tokenizer.json

# ONNX Runtime shared library (bundled — not in standard repos)
install -D -m 0755 %{SOURCE3} \
    %{buildroot}%{_prefix}/lib/omni-search/libonnxruntime.so.1.26.0
ln -sf libonnxruntime.so.1.26.0 \
    %{buildroot}%{_prefix}/lib/omni-search/libonnxruntime.so

# systemd unit
install -D -m 0644 packaging/omni-search-plugin.service \
    %{buildroot}%{_unitdir}/omni-search-plugin.service

# Roster drop-in: the server upserts this into the plugins roster on boot, so
# installing this package is all it takes for the provisioner to converge it.
install -D -m 0644 packaging/plugins.d/search.json \
    %{buildroot}%{_datadir}/omni/plugins.d/search.json

# sysusers / tmpfiles
install -D -m 0644 packaging/sysusers.d/omni-search.conf \
    %{buildroot}%{_sysusersdir}/omni-search.conf
install -D -m 0644 packaging/tmpfiles.d/omni-search.conf \
    %{buildroot}%{_tmpfilesdir}/omni-search.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/search-plugin.ini \
    %{buildroot}%{_sysconfdir}/omni/search-plugin.ini

%pre
# Create the service user before files are unpacked so chown works.
# --replace links the inline definition to the on-disk path so a later
# systemd-sysusers run is idempotent.
systemd-sysusers --replace=%{_sysusersdir}/omni-search.conf - <<'EOF'
u omni-search - "Omni search plugin" /var/lib/omni-search /sbin/nologin
EOF

%post
# The plugin saves its own settings from the Plugins page, so its service
# user owns the file. Every install and upgrade: rpm unpacks it as root.
chown omni-search: %{_sysconfdir}/omni/search-plugin.ini || :
systemd-tmpfiles --create %{_tmpfilesdir}/omni-search.conf || :

# Create the Postgres role and database. Idempotent — safe on an
# already-initialised cluster. Skipped if PostgreSQL is not running.
# Binaries come from PGDG: the runuser login shell's PATH does not include
# /usr/pgsql-18/bin, so use full paths.
PGBIN=/usr/pgsql-18/bin
if "${PGBIN}/pg_isready" -q 2>/dev/null; then
    runuser -l postgres -c "${PGBIN}/psql -w -v ON_ERROR_STOP=0 -q postgres" <<'PGSQL' || :
DO $$ BEGIN
    IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'omni-search') THEN
        CREATE ROLE "omni-search" LOGIN;
    END IF;
END $$;
SELECT 'CREATE DATABASE omni_search OWNER "omni-search"'
    WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = 'omni_search') \gexec
PGSQL

    # The plugin needs pgvector 0.8.0 or later in its database. Creating the
    # extension takes a superuser, so do it here; failure (pgvector not
    # installed yet) is tolerated and surfaces on the plugin roster instead.
    runuser -l postgres -c "${PGBIN}/psql -w -q omni_search -c 'CREATE EXTENSION IF NOT EXISTS vector'" || :

    HBA=/var/lib/pgsql/18/data/pg_hba.conf
    if [ -f "${HBA}" ] && ! grep -q "^local.*omni-search.*peer" "${HBA}"; then
        sed -i '1s/^/local   all             omni-search                             peer\n/' "${HBA}"
        systemctl reload postgresql-18 2>/dev/null || :
    fi
fi

systemctl daemon-reload || :

case "${1:-1}" in
1)
    # Not enabled here — omni-provision starts this unit per the plugins roster.
    cat <<'EOF'

omni-search-plugin installed.

No API key to inject: the plugin bootstraps over the peer-checked socket at /run/omni/bootstrap.sock at startup.
It runs as omni-search so the server issues it only its own search-plugin key.
Any other secret (LLM_API_KEY, SEARCH_DATABASE_URL) goes in a systemd drop-in:

  mkdir -p /etc/systemd/system/omni-search-plugin.service.d
  cat > /etc/systemd/system/omni-search-plugin.service.d/secrets.conf <<'CONF'
  [Service]
  Environment=LLM_API_KEY=...
  CONF
  chmod 600 /etc/systemd/system/omni-search-plugin.service.d/secrets.conf
  systemctl daemon-reload && systemctl start omni-search-plugin.service

The Postgres role and database are created automatically during install.
If PostgreSQL was not running during install:
  sudo -u postgres createuser --login omni-search
  sudo -u postgres createdb --owner=omni-search omni_search

pgvector 0.8.0 or later must be installed in PostgreSQL for the plugin to
register; without it the plugin shows as unconfigured on the roster. Install it,
then run as a superuser:
  sudo -u postgres /usr/pgsql-18/bin/psql omni_search -c 'CREATE EXTENSION IF NOT EXISTS vector'

The ONNX Runtime library and model files are bundled under /usr/lib/omni-search/.
EOF
    ;;
2)
    cat <<'EOF'

If this upgrade moves vectors into PostgreSQL (pgvector 0.8.0 or later), the
corpus is re-embedded on the next sweep, and any old vecstore directory under
/var/lib/omni-search is unused and may be deleted.

EOF
    ;;
esac

%preun
case "${1:-0}" in
0)
    # Full uninstall (not upgrade): stop and disable before files are removed.
    systemctl disable --now omni-search-plugin.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%posttrans
# An upgrade takes effect by itself: restart the service if it is running.
# --no-block, so a slow start never holds up the dnf transaction.
systemctl --no-block try-restart omni-search-plugin.service >/dev/null 2>&1 || :

%files
%{_bindir}/omni-search-plugin
%{_datadir}/omni/plugins.d/search.json
%{_prefix}/lib/omni-search/models/model_quantized.onnx
%{_prefix}/lib/omni-search/models/tokenizer.json
%{_prefix}/lib/omni-search/libonnxruntime.so.1.26.0
%{_prefix}/lib/omni-search/libonnxruntime.so
%{_unitdir}/omni-search-plugin.service
%{_sysusersdir}/omni-search.conf
%{_tmpfilesdir}/omni-search.conf
%config(noreplace) %{_sysconfdir}/omni/search-plugin.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
