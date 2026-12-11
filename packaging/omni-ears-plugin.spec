%global debug_package %{nil}

Name:           omni-ears-plugin
Version:        %{version}
Release:        %{release}
Summary:        Speech-to-text plugin for the omni GraphQL server
License:        Proprietary
BuildArch:      x86_64

# Source0: git archive of the omni module root (created by build-rpm.sh).
Source0:        omni-ears-plugin-%{version}.tar.gz
# Source1-4: Parakeet TDT ONNX export — downloaded by build-rpm.sh from the
# sherpa-onnx asr-models release (the int8 export of nvidia/parakeet-tdt-0.6b-v3).
# A token-and-duration transducer: it strides over silence instead of scoring
# a blank per frame, which is what makes it run in real time on a CPU.
Source1:        encoder.int8.onnx
Source2:        decoder.int8.onnx
Source3:        joiner.int8.onnx
Source4:        tokens.txt
# Source5: ONNX Runtime shared library — downloaded by build-rpm.sh from GitHub
# (https://github.com/microsoft/onnxruntime/releases, MIT license). The version
# must match the yalue/onnxruntime_go binding in plugins/ears/go.mod.
Source5:        libonnxruntime.so.1.26.0

BuildRequires:  golang >= 1.21
BuildRequires:  gcc

Requires:       systemd

%description
omni-ears-plugin transcribes speech for the omni GraphQL server. It registers
as a reverse-RPC plugin and exposes one handler, `transcribe`: audio in,
verbatim text out. It owns no tables and no workflow — what a transcript means
is the caller's concern.

Recognition runs in-process on the CPU via ONNX Runtime; no external
transcription service is required. Audio must be 16 kHz mono 16-bit PCM, which
the capturing client is responsible for producing; anything else is rejected by
name rather than resampled.

Callers pass a file id for stored recordings, and the plugin fetches the bytes
directly from the blob store with a presigned URL — audio never transits the
server.

%prep
%setup -q -n omni-ears-plugin-%{version}

%build
export CGO_ENABLED=1
# vendor/ is included in the source tarball; no network access needed here.
export GOFLAGS=-mod=vendor
export GOCACHE=%{_builddir}/gocache
# The plugin is its own Go module (example.com/omni-plugin-ears, with a replace
# to the repo root), so build from inside its directory to use its own go.mod.
cd plugins/ears
go build -trimpath -ldflags="-s -w" \
    -o %{_builddir}/omni-ears-plugin .
cd ../..

%install
# Binary
install -D -m 0755 %{_builddir}/omni-ears-plugin \
    %{buildroot}%{_bindir}/omni-ears-plugin

# Parakeet ONNX model files
install -D -m 0644 %{SOURCE1} %{buildroot}%{_prefix}/lib/omni-ears/models/encoder.int8.onnx
install -D -m 0644 %{SOURCE2} %{buildroot}%{_prefix}/lib/omni-ears/models/decoder.int8.onnx
install -D -m 0644 %{SOURCE3} %{buildroot}%{_prefix}/lib/omni-ears/models/joiner.int8.onnx
install -D -m 0644 %{SOURCE4} %{buildroot}%{_prefix}/lib/omni-ears/models/tokens.txt

# ONNX Runtime shared library (bundled — not in standard repos)
install -D -m 0755 %{SOURCE5} \
    %{buildroot}%{_prefix}/lib/omni-ears/libonnxruntime.so.1.26.0
ln -sf libonnxruntime.so.1.26.0 \
    %{buildroot}%{_prefix}/lib/omni-ears/libonnxruntime.so

# systemd unit
install -D -m 0644 packaging/omni-ears-plugin.service \
    %{buildroot}%{_unitdir}/omni-ears-plugin.service

# Roster drop-in: the server upserts this into the plugins roster on boot, so
# installing this package is all it takes for the provisioner to converge it.
install -D -m 0644 packaging/plugins.d/ears.json \
    %{buildroot}%{_datadir}/omni/plugins.d/ears.json

# sysusers / tmpfiles
install -D -m 0644 packaging/sysusers.d/omni-ears.conf \
    %{buildroot}%{_sysusersdir}/omni-ears.conf
install -D -m 0644 packaging/tmpfiles.d/omni-ears.conf \
    %{buildroot}%{_tmpfilesdir}/omni-ears.conf

# Default non-sensitive config (%config noreplace: admin edits survive upgrades)
install -D -m 0644 configs/ears-plugin.ini \
    %{buildroot}%{_sysconfdir}/omni/ears-plugin.ini

%pre
# Create the service user before files are unpacked so chown works.
systemd-sysusers --replace=%{_sysusersdir}/omni-ears.conf - <<'EOF'
u omni-ears - "Omni ears (speech-to-text) plugin" /var/lib/omni-ears /sbin/nologin
EOF

%post
systemd-tmpfiles --create %{_tmpfilesdir}/omni-ears.conf || :
systemctl daemon-reload || :

case "${1:-1}" in
1)
    # Not enabled here — omni-provision starts this unit per the plugins roster.
    cat <<'EOF'

omni-ears-plugin installed.

No API key to inject: the plugin bootstraps over the peer-checked socket at /run/omni/bootstrap.sock at startup.
It runs as omni-ears so the server issues it only its own ears-plugin key.

The Parakeet model and ONNX Runtime are bundled under /usr/lib/omni-ears/.

Callers reach it through the server:

  POST /plugin/transcribe  {"file_id": "..."}   -> {"text": "..."}
  POST /plugin/transcribe  {"wav": "<base64>"}  -> {"text": "..."}

Audio must be 16 kHz mono 16-bit PCM WAV. The plugin does not resample —
the client that captured the audio converts it.
EOF
    ;;
2)
    cat <<'EOF'

omni-ears-plugin upgraded. Restart the service to pick up the new binary:

  systemctl restart omni-ears-plugin.service

EOF
    ;;
esac

%preun
case "${1:-0}" in
0)
    # Full uninstall (not upgrade): stop and disable before files are removed.
    systemctl disable --now omni-ears-plugin.service >/dev/null 2>&1 || :
    ;;
esac

%postun
systemctl daemon-reload || :

%files
%{_bindir}/omni-ears-plugin
%{_datadir}/omni/plugins.d/ears.json
%{_prefix}/lib/omni-ears/models/encoder.int8.onnx
%{_prefix}/lib/omni-ears/models/decoder.int8.onnx
%{_prefix}/lib/omni-ears/models/joiner.int8.onnx
%{_prefix}/lib/omni-ears/models/tokens.txt
%{_prefix}/lib/omni-ears/libonnxruntime.so.1.26.0
%{_prefix}/lib/omni-ears/libonnxruntime.so
%{_unitdir}/omni-ears-plugin.service
%{_sysusersdir}/omni-ears.conf
%{_tmpfilesdir}/omni-ears.conf
%config(noreplace) %{_sysconfdir}/omni/ears-plugin.ini

%changelog
* %(date "+%a %b %d %Y") Build System <build@localhost> - %{version}-%{release}
- Initial package
