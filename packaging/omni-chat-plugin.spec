%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni-chat-plugin
Version:        %{version}
Release:        %{release}
Summary:        Chat plugin for the omni GraphQL server
License:        Proprietary
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-rpm.sh).
Source0:        omni-chat-plugin-%{version}.tar.gz

BuildRequires:  golang >= 1.21

Requires:       systemd

%description
omni-chat-plugin is the omni chat plugin: model-backed chat turns over an
OpenAI-compatible chat-completions wire, reached through the server at
POST /plugin/chat.turn. It registers with the omni GraphQL server as a
reverse-RPC plugin and records its spend per turn.

%prep
%setup -q -n omni-chat-plugin-%{version}

%build
export CGO_ENABLED=0
# vendor/ is included in the source tarball; no network access needed here.
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
# The plugin is its own Go module (example.com/omni-plugin-chat, with a
# replace to the repo root), so build from inside its directory to use its
# own go.mod.
cd plugins/chat
go build -trimpath -ldflags="-s -w" \
    -o %{_builddir}/omni-chat-plugin .
cd ../..

%install
# Binary
install -D -m 0755 %{_builddir}/omni-chat-plugin \
    %{buildroot}%{_bindir}/omni-chat-plugin

# systemd unit
install -D -m 0644 packaging/omni-chat-plugin.service \
    %{buildroot}%{_unitdir}/omni-chat-plugin.service

# Roster drop-in: the server upserts this into the plugins roster on boot, so
# installing this package is all it takes for the provisioner to converge it.
install -D -m 0644 packaging/plugins.d/chat.json \
    %{buildroot}%{_datadir}/omni/plugins.d/chat.json

# sysusers
install -D -m 0644 packaging/sysusers.d/omni-chat.conf \
    %{buildroot}%{_sysusersdir}/omni-chat.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/chat-plugin.ini \
    %{buildroot}%{_sysconfdir}/omni/chat-plugin.ini

%pre
# Create the service user before files are unpacked so chown works.
systemd-sysusers --replace=%{_sysusersdir}/omni-chat.conf - <<'EOF'
u omni-chat - "Omni chat plugin" /var/lib/omni-chat /sbin/nologin
EOF

%post
systemctl daemon-reload || :

case "${1:-1}" in
1)
    # Not enabled here — omni-provision starts this unit per the plugins roster.
    cat <<'EOF'

omni-chat-plugin installed.

No API key to inject: the plugin bootstraps over the peer-checked socket at /run/omni/bootstrap.sock at startup.
It runs as omni-chat so the server issues it only its own chat-plugin key.

Set at minimum in /etc/omni/chat-plugin.ini:

  CHAT_MODEL = muse-spark-1.3-contributor

and put the model API key in /etc/omni/chat-plugin.secrets
(0600, owned by root) — it must never go in the ini file:

  CHAT_API_KEY=...

Callers reach it through the server:

  POST /plugin/chat.turn  {"input": "hello"}
    -> {"reply": "..."}

EOF
    ;;
2)
    cat <<'EOF'

omni-chat-plugin upgraded. Restart the service to pick up the new binary:

  systemctl restart omni-chat-plugin.service

EOF
    ;;
esac

%preun
case "${1:-0}" in
0)
    # Full uninstall (not upgrade): stop and disable before files are removed.
    systemctl disable --now omni-chat-plugin.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%files
%{_bindir}/omni-chat-plugin
%{_datadir}/omni/plugins.d/chat.json
%{_unitdir}/omni-chat-plugin.service
%{_sysusersdir}/omni-chat.conf
%config(noreplace) %{_sysconfdir}/omni/chat-plugin.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
