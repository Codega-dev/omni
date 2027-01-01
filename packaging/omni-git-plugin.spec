%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni-git-plugin
Version:        %{version}
Release:        %{release}
Summary:        Git file plugin for the omni GraphQL server
License:        BSD-3-Clause
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-git-rpm.sh).
Source0:        omni-git-plugin-%{version}.tar.gz

BuildRequires:  golang >= 1.27
BuildRequires:  git

Requires:       git
Requires:       systemd

%description
omni-git-plugin manages a git repository clone and exposes file operations
(read, write, directory listing) and branch management (worktree create/merge/
delete for draft workflows) as reverse-RPC handlers registered with the omni
GraphQL server.

The plugin handles the full git lifecycle: fetch, checkout, worktree management,
and SSH deploy key authentication. It is the file-system backend for the garnish
WYSIWYG designer and the omni wiki plugin.

%prep
%setup -q -n omni-git-plugin-%{version}

%build
export CGO_ENABLED=0
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
# The plugin is its own Go module (example.com/omni-plugin-git, with a
# replace to the repo root), so build from inside its directory to use its
# own go.mod + vendor/.
cd plugins/git
go build -trimpath -ldflags="-s -w" \
    -o %{_builddir}/omni-git-plugin .
cd ../..

%install
# Binary
install -D -m 0755 %{_builddir}/omni-git-plugin \
    %{buildroot}%{_bindir}/omni-git-plugin

# systemd unit
install -D -m 0644 packaging/omni-git-plugin.service \
    %{buildroot}%{_unitdir}/omni-git-plugin.service

# Roster drop-in: the server upserts this into the plugins roster on boot, so
# installing this package is all it takes for the provisioner to converge it.
install -D -m 0644 packaging/plugins.d/git.json \
    %{buildroot}%{_datadir}/omni/plugins.d/git.json

# sysusers / tmpfiles
install -D -m 0644 packaging/sysusers.d/omni-git.conf \
    %{buildroot}%{_sysusersdir}/omni-git.conf
install -D -m 0644 packaging/tmpfiles.d/omni-git.conf \
    %{buildroot}%{_tmpfilesdir}/omni-git.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/git-plugin.ini \
    %{buildroot}%{_sysconfdir}/omni/git-plugin.ini


%pre
# Create the service user before files are unpacked so chown works.
systemd-sysusers --replace=%{_sysusersdir}/omni-git.conf - <<'EOF'
u omni-git - "Omni git plugin" /var/cache/omni-git /sbin/nologin
EOF

%post
# The plugin saves its own settings from the Plugins page, so its service
# user owns the file. Every install and upgrade: rpm unpacks it as root.
chown omni-git: %{_sysconfdir}/omni/git-plugin.ini || :
systemd-tmpfiles --create %{_tmpfilesdir}/omni-git.conf || :
systemctl daemon-reload || :

case "${1:-1}" in
1)
    # Not enabled here — omni-provision starts this unit per the plugins roster.
    cat <<'EOF'

omni-git-plugin installed.

No API key to inject: the plugin bootstraps over the peer-checked socket at /run/omni/bootstrap.sock at startup.
It runs as omni-git so the server issues it only its own git-plugin key.
The repo settings live in /etc/omni/git-plugin.ini — without GIT_REPO_URL
the plugin still starts and registers, but reports itself as needing
configuration:

  edit /etc/omni/git-plugin.ini:
    GIT_REPO_URL = git@gitlab.com:your-org/your-repo.git
    GIT_SSH_KEY = /etc/omni/git-deploy-key

Review /etc/omni/git-plugin.ini and confirm GIT_REPO_DIR matches the
unit's StateDirectory (/var/cache/omni-git).

If using a deploy key, install it owned by omni-git:
  install -m 600 -o omni-git /path/to/deploy-key /etc/omni/git-deploy-key

Start the service (requires omni.service to be running first):
  systemctl start omni-git-plugin.service
  journalctl -fu omni-git-plugin

EOF
    ;;
esac

%preun
case "${1:-0}" in
0)
    systemctl disable --now omni-git-plugin.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%posttrans
# An upgrade takes effect by itself: restart the service if it is running.
# --no-block, so a slow start never holds up the dnf transaction.
systemctl --no-block try-restart omni-git-plugin.service >/dev/null 2>&1 || :

%files
%{_bindir}/omni-git-plugin
%{_unitdir}/omni-git-plugin.service
%{_datadir}/omni/plugins.d/git.json
%{_sysusersdir}/omni-git.conf
%{_tmpfilesdir}/omni-git.conf
%config(noreplace) %{_sysconfdir}/omni/git-plugin.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
