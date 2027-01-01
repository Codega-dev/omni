%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni-warehouse-plugin
Version:        %{version}
Release:        %{release}
Summary:        Warehouse metrics sync plugin for the omni GraphQL server
License:        BSD-3-Clause
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-rpm.sh).
Source0:        omni-warehouse-plugin-%{version}.tar.gz

BuildRequires:  golang >= 1.27
BuildRequires:  gcc

Requires:       systemd

%description
omni-warehouse-plugin syncs warehouse metrics for the omni GraphQL server. It
registers as a reverse-RPC plugin and exposes warehouse datasets, sync runs,
and metric snapshots. Data is loaded from a JSON datasets file, and CSV exports
sit in the plugin's state directory outside /home.

%prep
%setup -q -n omni-warehouse-plugin-%{version}

%build
export CGO_ENABLED=0
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
cd plugins/warehouse
go build -trimpath -ldflags="-s -w" -o %{_builddir}/omni-warehouse-plugin .
cd ../..

%install
install -D -m 0755 %{_builddir}/omni-warehouse-plugin \
    %{buildroot}%{_bindir}/omni-warehouse-plugin

install -D -m 0644 packaging/omni-warehouse-plugin.service \
    %{buildroot}%{_unitdir}/omni-warehouse-plugin.service

# Roster drop-in: installing this package is all it takes for the
# provisioner to converge it.
install -D -m 0644 packaging/plugins.d/warehouse.json \
    %{buildroot}%{_datadir}/omni/plugins.d/warehouse.json

# sysusers / tmpfiles
install -D -m 0644 packaging/sysusers.d/omni-warehouse.conf \
    %{buildroot}%{_sysusersdir}/omni-warehouse.conf
install -D -m 0644 packaging/tmpfiles.d/omni-warehouse.conf \
    %{buildroot}%{_tmpfilesdir}/omni-warehouse.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/warehouse-plugin.ini \
    %{buildroot}%{_sysconfdir}/omni/warehouse-plugin.ini

install -D -m 0644 configs/warehouse-datasets.json \
    %{buildroot}%{_sysconfdir}/omni/warehouse-datasets.json

%pre
systemd-sysusers --replace=%{_sysusersdir}/omni-warehouse.conf - <<'EOF'
u omni-warehouse - "Omni warehouse metrics sync plugin" /var/lib/omni-warehouse /sbin/nologin
EOF

%post
# The plugin saves its own settings from the Plugins page, so its service
# user owns the file. Every install and upgrade: rpm unpacks it as root.
chown omni-warehouse: %{_sysconfdir}/omni/warehouse-plugin.ini || :
systemd-tmpfiles --create %{_tmpfilesdir}/omni-warehouse.conf || :
systemctl daemon-reload || :
cat <<'EOF'

omni-warehouse-plugin installed.

No API key to inject: the plugin bootstraps over the peer-checked socket at /run/omni/bootstrap.sock at startup.
It runs as omni-warehouse so the server issues it only its own warehouse-plugin key.

List datasets in /etc/omni/warehouse-datasets.json, put each CSV where omni-warehouse can read it
outside /home (for example /var/lib/omni-warehouse), and restart the plugin after editing the file.

EOF

%preun
case "${1:-0}" in
0)
    # Full uninstall (not upgrade): stop and disable before files are removed.
    systemctl disable --now omni-warehouse-plugin.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%posttrans
# An upgrade takes effect by itself: restart the service if it is running.
# --no-block, so a slow start never holds up the dnf transaction.
systemctl --no-block try-restart omni-warehouse-plugin.service >/dev/null 2>&1 || :

%files
%{_bindir}/omni-warehouse-plugin
%{_datadir}/omni/plugins.d/warehouse.json
%{_unitdir}/omni-warehouse-plugin.service
%{_sysusersdir}/omni-warehouse.conf
%{_tmpfilesdir}/omni-warehouse.conf
%config(noreplace) %{_sysconfdir}/omni/warehouse-plugin.ini
%config(noreplace) %{_sysconfdir}/omni/warehouse-datasets.json

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
