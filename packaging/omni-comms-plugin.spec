%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni-comms-plugin
Version:        %{version}
Release:        %{release}
Summary:        Outbound email plugin for the omni GraphQL server
License:        BSD-3-Clause
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-rpm.sh).
Source0:        omni-comms-plugin-%{version}.tar.gz

BuildRequires:  golang >= 1.27

Requires:       systemd
Requires:       clamav clamav-update

%description
omni-comms-plugin is the omni communications plugin: outbound delivery
(comms.send across email/sms/whatsapp) plus inbound mailbox polling that
routes mail to owner handlers. Attachment bytes are verdicts by a
fork-per-scan clamscan batch (zero idle RAM by design — no clamd).
Outbound email goes through the configured SMTP relay (STARTTLS by
default, implicit TLS optional) with a per-call recipient cap.

%prep
%setup -q -n omni-comms-plugin-%{version}

%build
export CGO_ENABLED=0
# vendor/ is included in the source tarball; no network access needed here.
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
# The plugin is its own Go module (example.com/omni-plugin-comms, with a
# replace to the repo root), so build from inside its directory to use its
# own go.mod.
cd plugins/comms
go build -trimpath -ldflags="-s -w" \
    -o %{_builddir}/omni-comms-plugin .
cd ../..

%install
# Binary
install -D -m 0755 %{_builddir}/omni-comms-plugin \
    %{buildroot}%{_bindir}/omni-comms-plugin

# systemd unit
install -D -m 0644 packaging/omni-comms-plugin.service \
    %{buildroot}%{_unitdir}/omni-comms-plugin.service

# Roster drop-in: the server upserts this into the plugins roster on boot, so
# installing this package is all it takes for the provisioner to converge it.
install -D -m 0644 packaging/plugins.d/comms.json \
    %{buildroot}%{_datadir}/omni/plugins.d/comms.json

# sysusers
install -D -m 0644 packaging/sysusers.d/omni-comms.conf \
    %{buildroot}%{_sysusersdir}/omni-comms.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/comms-plugin.ini \
    %{buildroot}%{_sysconfdir}/omni/comms-plugin.ini

%pre
# Create the service user before files are unpacked so chown works.
systemd-sysusers --replace=%{_sysusersdir}/omni-comms.conf - <<'EOF'
u omni-comms - "Omni comms (outbound email) plugin" /var/lib/omni-comms /sbin/nologin
EOF

%post
# The plugin saves its own settings from the Plugins page, so its service
# user owns the file. Every install and upgrade: rpm unpacks it as root.
chown omni-comms: %{_sysconfdir}/omni/comms-plugin.ini || :
systemctl daemon-reload || :

case "${1:-1}" in
1)
    # Not enabled here — omni-provision starts this unit per the plugins roster.
    cat <<'EOF'

omni-comms-plugin installed.

No API key to inject: the plugin bootstraps over the peer-checked socket at /run/omni/bootstrap.sock at startup.
It runs as omni-comms so the server issues it only its own comms-plugin key.

Set at minimum in /etc/omni/comms-plugin.ini:

  COMMS_SMTP_HOST = mail.example.com
  COMMS_FROM_ADDRESS = comms@example.com

and put the SMTP password in /etc/omni/comms-plugin.secrets
(0600, owned by root) — it must never go in the ini file:

  COMMS_SMTP_PASSWORD=...

Callers reach it through the server:

  POST /plugin/comms.send  {"to": ["a@example.com"], "subject": "...", "text": "..."}
    -> {"messageId": "...", "accepted": 1}

EOF
    ;;
esac

%preun
case "${1:-0}" in
0)
    # Full uninstall (not upgrade): stop and disable before files are removed.
    systemctl disable --now omni-comms-plugin.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%posttrans
# An upgrade takes effect by itself: restart the service if it is running.
# --no-block, so a slow start never holds up the dnf transaction.
systemctl --no-block try-restart omni-comms-plugin.service >/dev/null 2>&1 || :

%files
%{_bindir}/omni-comms-plugin
%{_datadir}/omni/plugins.d/comms.json
%{_unitdir}/omni-comms-plugin.service
%{_sysusersdir}/omni-comms.conf
%config(noreplace) %{_sysconfdir}/omni/comms-plugin.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
