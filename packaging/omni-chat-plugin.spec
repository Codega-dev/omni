%global debug_package %{nil}
# build-rpm.sh passes version and release with --define; these fallbacks only
# let the spec parse standalone (rpmspec -P) without them.
%{!?version:%global version 0.0.0}
%{!?release:%global release 0}

Name:           omni-chat-plugin
Version:        %{version}
Release:        %{release}
Summary:        Chat plugin for the omni GraphQL server
License:        BSD-3-Clause
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-rpm.sh).
Source0:        omni-chat-plugin-%{version}.tar.gz
# Source1: ONNX Runtime shared library — downloaded by build-rpm.sh from GitHub
# (https://github.com/microsoft/onnxruntime/releases, MIT license). The version
# must match the yalue/onnxruntime_go binding in plugins/chat/go.mod.
Source1:        libonnxruntime.so.1.26.0

BuildRequires:  golang >= 1.27
BuildRequires:  gcc

Requires:       systemd

%description
omni-chat-plugin is the omni chat plugin: model-backed chat turns over an
OpenAI-compatible chat-completions wire, reached through the server at
POST /plugin/chat.turn. It registers with the omni GraphQL server as a
reverse-RPC plugin and records its spend per turn.

It also serves `transcribe`: a 16 kHz mono 16-bit PCM WAV in, verbatim text
out. Recognition runs in-process on the CPU via ONNX Runtime with the
Parakeet model; the model is not bundled — turn voice on with
CHAT_VOICE_DOWNLOAD = true in /etc/omni/chat-plugin.ini (the pinned model is
downloaded into the service's state directory) or supply the files yourself
with CHAT_VOICE_MODEL_DIR. Voice is optional and a model that does not load
leaves chat serving without it.

%prep
%setup -q -n omni-chat-plugin-%{version}

%build
# cgo: the transcribe handler links ONNX Runtime through yalue/onnxruntime_go.
export CGO_ENABLED=1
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

# ONNX Runtime shared library (bundled — not in standard repos)
install -D -m 0755 %{SOURCE1} \
    %{buildroot}%{_prefix}/lib/omni-chat/libonnxruntime.so.1.26.0
ln -sf libonnxruntime.so.1.26.0 \
    %{buildroot}%{_prefix}/lib/omni-chat/libonnxruntime.so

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
# The plugin saves its own settings from the Plugins page, so its service
# user owns the file. Every install and upgrade: rpm unpacks it as root.
chown omni-chat: %{_sysconfdir}/omni/chat-plugin.ini || :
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
  POST /plugin/transcribe  {"wav": "<base64>"}  -> {"text": "...", "seconds": ..., "model": "...", "words": [{"text": "...", "start_ms": 0, "end_ms": 0}]}

The ONNX Runtime library is bundled under /usr/lib/omni-chat/.
The Parakeet model is not bundled: set CHAT_VOICE_DOWNLOAD = true in
/etc/omni/chat-plugin.ini to download it (about 670 MB once, into the
service's state directory), or supply the four model files yourself with
CHAT_VOICE_MODEL_DIR. An upgrade from a version that carried the model
turns voice off until CHAT_VOICE_DOWNLOAD = true is set.
Audio must be 16 kHz mono 16-bit PCM WAV; the plugin does not resample.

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

%posttrans
# An upgrade takes effect by itself: restart the service if it is running.
# --no-block, so a slow start never holds up the dnf transaction.
systemctl --no-block try-restart omni-chat-plugin.service >/dev/null 2>&1 || :

%files
%{_bindir}/omni-chat-plugin
%{_datadir}/omni/plugins.d/chat.json
%{_prefix}/lib/omni-chat/libonnxruntime.so.1.26.0
%{_prefix}/lib/omni-chat/libonnxruntime.so
%{_unitdir}/omni-chat-plugin.service
%{_sysusersdir}/omni-chat.conf
%config(noreplace) %{_sysconfdir}/omni/chat-plugin.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
