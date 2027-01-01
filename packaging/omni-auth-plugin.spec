%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni-auth-plugin
Version:        %{version}
Release:        %{release}
Summary:        Identity issuance plugin for the omni GraphQL server
License:        BSD-3-Clause
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-rpm.sh).
Source0:        omni-auth-plugin-%{version}.tar.gz

BuildRequires:  golang >= 1.27

Requires:       systemd

%description
omni-auth-plugin owns every way a bearer comes into existence except the
operator token: OIDC SSO (Google, Entra, Keycloak via connection rows),
passwordless email OTP (via the comms plugin), and — as declared but
unimplemented Phase-4 stubs — Active Directory, quarantined local
passwords, TOTP/WebAuthn second factors, and SAML.

The server keeps validating (HMAC Issuer secret, Authenticator,
permission_version staleness) and keeps the state-cookie, redirect, and
mint machinery; the plugin resolves verified identities to core Users
rows through the GraphQL API and never signs anything, never touches
Postgres directly, and never stores a password in the core schema.

Its vocabulary (auth_connections, auth_challenges, plus the stub tables
auth_credentials, auth_factors, auth_recovery_codes) is proposed at
registration and approved by an operator via /schema/apply; challenge
state lives in the plugin process (v1) with the AuthChallenges table as
the declared durability follow-up.

%prep
%setup -q -n omni-auth-plugin-%{version}

%build
export CGO_ENABLED=0
# vendor/ is included in the source tarball; no network access needed here.
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
# The plugin is its own Go module (example.com/omni-plugin-auth, with a
# replace to the repo root), so build from inside its directory to use its
# own go.mod.
cd plugins/auth
go build -trimpath -ldflags="-s -w" \
    -o %{_builddir}/omni-auth-plugin .
cd ../..

%install
# Binary
install -D -m 0755 %{_builddir}/omni-auth-plugin \
    %{buildroot}%{_bindir}/omni-auth-plugin

# systemd unit
install -D -m 0644 packaging/omni-auth-plugin.service \
    %{buildroot}%{_unitdir}/omni-auth-plugin.service

# Roster drop-in: the server upserts this into the plugins roster on boot, so
# installing this package is all it takes for the provisioner to converge it.
install -D -m 0644 packaging/plugins.d/auth.json \
    %{buildroot}%{_datadir}/omni/plugins.d/auth.json

# sysusers
install -D -m 0644 packaging/sysusers.d/omni-auth.conf \
    %{buildroot}%{_sysusersdir}/omni-auth.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/auth-plugin.ini \
    %{buildroot}%{_sysconfdir}/omni/auth-plugin.ini

%pre
# Create the service user before files are unpacked so chown works.
systemd-sysusers --replace=%{_sysusersdir}/omni-auth.conf - <<'EOF'
u omni-auth - "Omni auth (identity issuance) plugin" /var/lib/omni-auth /sbin/nologin
EOF

%post
# The plugin saves its own settings from the Plugins page, so its service
# user owns the file. Every install and upgrade: rpm unpacks it as root.
chown omni-auth: %{_sysconfdir}/omni/auth-plugin.ini || :
systemctl daemon-reload || :

case "${1:-1}" in
1)
    # Not enabled here — omni-provision starts this unit per the plugins roster.
    cat <<'EOF'

omni-auth-plugin installed.

No API key to inject: the plugin bootstraps over the peer-checked socket at /run/omni/bootstrap.sock at startup.
It runs as omni-auth so the server issues it only its own auth-plugin key.
OIDC client secrets go in a systemd drop-in (never the ini file):

  mkdir -p /etc/systemd/system/omni-auth-plugin.service.d
  cat > /etc/systemd/system/omni-auth-plugin.service.d/secrets.conf <<'CONF'
  [Service]
  Environment=AUTH_OIDC_GOOGLE_SECRET=...
  CONF
  chmod 600 /etc/systemd/system/omni-auth-plugin.service.d/secrets.conf
  systemctl daemon-reload && systemctl start omni-auth-plugin.service

After install, approve the trust verdict and the vocabulary proposal:

  POST /plugins/approve {"id": "<row id>", "approved": true}
  POST /schema/apply {"fragment": "auth", ...}

Until then the server reports the plugin pending / needs-schema, by design.
The OIDC callback keeps working throughout: unresolved-by-plugin
identities fall back to local findOrLink until the plugin is connected.

Callers reach it through the server:

  POST /plugin/auth.describe  {}
    -> {"connections": [{"name": "email", "type": "email", ...}]}

EOF
    ;;
esac

%preun
case "${1:-0}" in
0)
    # Full uninstall (not upgrade): stop and disable before files are removed.
    systemctl disable --now omni-auth-plugin.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%posttrans
# An upgrade takes effect by itself: restart the service if it is running.
# --no-block, so a slow start never holds up the dnf transaction.
systemctl --no-block try-restart omni-auth-plugin.service >/dev/null 2>&1 || :

%files
%{_bindir}/omni-auth-plugin
%{_datadir}/omni/plugins.d/auth.json
%{_unitdir}/omni-auth-plugin.service
%{_sysusersdir}/omni-auth.conf
%config(noreplace) %{_sysconfdir}/omni/auth-plugin.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
