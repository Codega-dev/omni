%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni-wiki-plugin
Version:        %{version}
Release:        %{release}
Summary:        GLFM wiki plugin for the omni GraphQL server
License:        BSD-3-Clause
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-wiki-rpm.sh).
Source0:        omni-wiki-plugin-%{version}.tar.gz

BuildRequires:  golang >= 1.27

Requires:       systemd

%description
omni-wiki-plugin reads GLFM markdown files from the git plugin's repository,
derives the sidebar hierarchy from YAML front matter and directory structure,
and serves page content to the garnish wiki viewer.

No database is required — all state is in memory, rebuilt at startup and on
demand. The plugin registers with the omni GraphQL server as a reverse-RPC
plugin and exposes wiki.tree, wiki.page, and wiki.refresh handlers.

%prep
%setup -q -n omni-wiki-plugin-%{version}

%build
export CGO_ENABLED=0
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
# The plugin is its own Go module (example.com/omni-plugin-wiki, with a
# replace to the repo root), so build from inside its directory to use its
# own go.mod + vendor/.
cd plugins/wiki
go build -trimpath -ldflags="-s -w" \
    -o %{_builddir}/omni-wiki-plugin .
cd ../..

%install
# Binary
install -D -m 0755 %{_builddir}/omni-wiki-plugin \
    %{buildroot}%{_bindir}/omni-wiki-plugin

# systemd unit
install -D -m 0644 packaging/omni-wiki-plugin.service \
    %{buildroot}%{_unitdir}/omni-wiki-plugin.service

# Roster drop-in: the server upserts this into the plugins roster on boot, so
# installing this package is all it takes for the provisioner to converge it.
install -D -m 0644 packaging/plugins.d/wiki.json \
    %{buildroot}%{_datadir}/omni/plugins.d/wiki.json

# sysusers / tmpfiles
install -D -m 0644 packaging/sysusers.d/omni-wiki.conf \
    %{buildroot}%{_sysusersdir}/omni-wiki.conf
install -D -m 0644 packaging/tmpfiles.d/omni-wiki.conf \
    %{buildroot}%{_tmpfilesdir}/omni-wiki.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/wiki-plugin.ini \
    %{buildroot}%{_sysconfdir}/omni/wiki-plugin.ini


%pre
# Create the service user before files are unpacked so chown works.
systemd-sysusers --replace=%{_sysusersdir}/omni-wiki.conf - <<'EOF'
u omni-wiki - "Omni wiki plugin" /var/lib/omni-wiki /sbin/nologin
EOF

%post
# The plugin saves its own settings from the Plugins page, so its service
# user owns the file. Every install and upgrade: rpm unpacks it as root.
chown omni-wiki: %{_sysconfdir}/omni/wiki-plugin.ini || :
systemd-tmpfiles --create %{_tmpfilesdir}/omni-wiki.conf || :
systemctl daemon-reload || :

case "${1:-1}" in
1)
    # Not enabled here — omni-provision starts this unit per the plugins roster.
    cat <<'EOF'

omni-wiki-plugin installed.

No API key to inject: the plugin bootstraps over the peer-checked socket at /run/omni/bootstrap.sock at startup.
It runs as omni-wiki so the server issues it only its own wiki-plugin key.

Review /etc/omni/wiki-plugin.ini and set at minimum:
  OMNI_ENDPOINT = https://<omni-host>/query

The plugin reads wiki content from the git plugin by default (WIKI_BACKEND=git).
To point it at a specific git worktree, set WIKI_GIT_WORKTREE in the ini file.
When the pages are in a folder of the repository, set WIKI_CONTENT_DIR to it.
To read the omni server's Files store instead, set WIKI_BACKEND=server.

Start the service:
  systemctl start omni-wiki-plugin.service
  journalctl -fu omni-wiki-plugin

EOF
    ;;
esac

%preun
case "${1:-0}" in
0)
    systemctl disable --now omni-wiki-plugin.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%posttrans
# An upgrade takes effect by itself: restart the service if it is running.
# --no-block, so a slow start never holds up the dnf transaction.
systemctl --no-block try-restart omni-wiki-plugin.service >/dev/null 2>&1 || :

%files
%{_bindir}/omni-wiki-plugin
%{_unitdir}/omni-wiki-plugin.service
%{_datadir}/omni/plugins.d/wiki.json
%{_sysusersdir}/omni-wiki.conf
%{_tmpfilesdir}/omni-wiki.conf
%config(noreplace) %{_sysconfdir}/omni/wiki-plugin.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
