%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni-accounting-plugin
Version:        %{version}
Release:        %{release}
Summary:        Money-loop plugin for the omni GraphQL server
License:        BSD-3-Clause
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-rpm.sh).
Source0:        omni-accounting-plugin-%{version}.tar.gz

BuildRequires:  golang >= 1.27
BuildRequires:  gcc

Requires:       systemd

%description
omni-accounting-plugin keeps the books for the omni GraphQL server. It
registers as a reverse-RPC plugin and exposes ledger postings, customer
invoices with UBL documents, and rule-based bank reconciliation. Money
writes are idempotent on natural keys, and the plugin owns no workflow -
what a balance MEANS is the caller's concern.

%prep
%setup -q -n omni-accounting-plugin-%{version}

%build
export CGO_ENABLED=0
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
cd plugins/accounting
go build -trimpath -ldflags="-s -w" -o %{_builddir}/omni-accounting-plugin .
cd ../..

%install
install -D -m 0755 %{_builddir}/omni-accounting-plugin \
    %{buildroot}%{_bindir}/omni-accounting-plugin

install -D -m 0644 packaging/omni-accounting-plugin.service \
    %{buildroot}%{_unitdir}/omni-accounting-plugin.service

# Roster drop-in: installing this package is all it takes for the
# provisioner to converge it.
install -D -m 0644 packaging/plugins.d/accounting.json \
    %{buildroot}%{_datadir}/omni/plugins.d/accounting.json

# sysusers / tmpfiles
install -D -m 0644 packaging/sysusers.d/omni-accounting.conf \
    %{buildroot}%{_sysusersdir}/omni-accounting.conf
install -D -m 0644 packaging/tmpfiles.d/omni-accounting.conf \
    %{buildroot}%{_tmpfilesdir}/omni-accounting.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/accounting-plugin.ini \
    %{buildroot}%{_sysconfdir}/omni/accounting-plugin.ini

%pre
systemd-sysusers --replace=%{_sysusersdir}/omni-accounting.conf - <<'EOF'
u omni-accounting - "Omni accounting (money loop) plugin" /var/lib/omni-accounting /sbin/nologin
EOF

%post
# The plugin saves its own settings from the Plugins page, so its service
# user owns the file. Every install and upgrade: rpm unpacks it as root.
chown omni-accounting: %{_sysconfdir}/omni/accounting-plugin.ini || :
systemd-tmpfiles --create %{_tmpfilesdir}/omni-accounting.conf || :
systemctl daemon-reload || :
cat <<'EOF'

omni-accounting-plugin installed.

No API key to inject: the plugin bootstraps over the peer-checked socket at /run/omni/bootstrap.sock at startup.
It runs as omni-accounting so the server issues it only its own accounting-plugin key.

EOF

%preun
case "${1:-0}" in
0)
    # Full uninstall (not upgrade): stop and disable before files are removed.
    systemctl disable --now omni-accounting-plugin.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%posttrans
# An upgrade takes effect by itself: restart the service if it is running.
# --no-block, so a slow start never holds up the dnf transaction.
systemctl --no-block try-restart omni-accounting-plugin.service >/dev/null 2>&1 || :

%files
%{_bindir}/omni-accounting-plugin
%{_datadir}/omni/plugins.d/accounting.json
%{_unitdir}/omni-accounting-plugin.service
%{_sysusersdir}/omni-accounting.conf
%{_tmpfilesdir}/omni-accounting.conf
%config(noreplace) %{_sysconfdir}/omni/accounting-plugin.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
