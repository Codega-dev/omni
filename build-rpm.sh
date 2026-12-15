#!/usr/bin/env bash
# Build all ten omni RPMs with rpmbuild.
#
# Prerequisites:
#   dnf install rpm-build go gcc git
#
# Usage:
#   ./build-rpm.sh              # 0.1.0-<git commit count>
#   ./build-rpm.sh 0.2.0        # 0.2.0-<git commit count>
#   ./build-rpm.sh 0.2.0 42     # 0.2.0-42 (explicit release override)

set -euo pipefail

if [ "$(uname -s)" != "Linux" ]; then
    echo "error: build-rpm.sh must run on Linux" >&2
    echo "       wsl bash build-rpm.sh" >&2
    exit 1
fi

cd "$(dirname "$0")"

VERSION=${1:-0.1.0}
RELEASE=${2:-$(git rev-list --count HEAD)}

mkdir -p build/models dist ~/rpmbuild/{SOURCES,SPECS,BUILD,RPMS,SRPMS}

# ── Source tarballs ───────────────────────────────────────────────────────────
# One vendored snapshot reused for all four packages.
echo "--> Creating vendored source snapshot"
TMPDIR=$(mktemp -d)
trap "rm -rf ${TMPDIR}" EXIT

rsync -a --exclude='.git/' --exclude='dist/' --exclude='build/' \
    --exclude='*.exe' --exclude='vendor/' \
    . "${TMPDIR}/omni-${VERSION}/"
# go.mod replaces glimmer with ../glimmer, so the sibling checkout has to sit
# beside the snapshot while vendoring. The tarballs carry only the vendored copy.
ln -s "$(cd ../glimmer && pwd)" "${TMPDIR}/glimmer"
( cd "${TMPDIR}/omni-${VERSION}" && go mod vendor )
# Each packaged plugin is its own Go module (plugins/<name>/go.mod with a
# replace to the repo root), so it needs its own vendor/ for the offline
# rpmbuild step. The rsync above excluded only the root vendor/.
for plug in git wiki search comms auth relay accounting chat; do
    ( cd "${TMPDIR}/omni-${VERSION}/plugins/${plug}" && go mod vendor )
done

for pkg in omni omni-git-plugin omni-wiki-plugin omni-search-plugin omni-comms-plugin omni-chat-plugin omni-auth-plugin omni-relay-plugin omni-accounting-plugin omni-backup; do
    tar -czf ~/rpmbuild/SOURCES/${pkg}-${VERSION}.tar.gz \
        -C "${TMPDIR}" \
        --transform "s|^omni-${VERSION}|${pkg}-${VERSION}|" \
        "omni-${VERSION}/"
done

# ── ONNX model files + runtime (cached after first download) ─────────────────
HF="https://huggingface.co/jinaai/jina-embeddings-v2-base-code/resolve/main"
[ -f build/models/model_quantized.onnx ] || \
    curl -fL --progress-bar -o build/models/model_quantized.onnx \
        "${HF}/onnx/model_quantized.onnx"
[ -f build/models/tokenizer.json ] || \
    curl -fL --progress-bar -o build/models/tokenizer.json "${HF}/tokenizer.json"

# Must match the ONNX Runtime version the yalue/onnxruntime_go binding in
# plugins/search/go.mod and plugins/chat/go.mod target (see its README / ORT_API_VERSION) — a
# mismatched .so fails at runtime with "requested API version not available".
ORT_VER=1.26.0
ORT_SO=libonnxruntime.so.${ORT_VER}
if [ ! -f "build/models/${ORT_SO}" ]; then
    echo "--> Downloading onnxruntime ${ORT_VER}"
    curl -fL --progress-bar \
        "https://github.com/microsoft/onnxruntime/releases/download/v${ORT_VER}/onnxruntime-linux-x64-${ORT_VER}.tgz" \
        | tar -xz --strip-components=2 -C build/models \
            "onnxruntime-linux-x64-${ORT_VER}/lib/${ORT_SO}"
fi

cp build/models/model_quantized.onnx   ~/rpmbuild/SOURCES/
cp build/models/tokenizer.json         ~/rpmbuild/SOURCES/
cp "build/models/${ORT_SO}"            ~/rpmbuild/SOURCES/

# ── Parakeet speech-to-text model (cached after first download) ───────────────
# The sherpa-onnx export of nvidia/parakeet-tdt-0.6b-v3. A token-and-duration
# transducer: it strides over silence rather than scoring a blank per frame,
# which is what lets it run ~9x faster than real time on a CPU. Shipped in omni-chat-plugin for its transcribe handler.
PARAKEET=sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8
if [ ! -f "build/models/${PARAKEET}/tokens.txt" ]; then
    echo "--> Downloading ${PARAKEET} (~470 MB)"
    curl -fL --progress-bar \
        "https://github.com/k2-fsa/sherpa-onnx/releases/download/asr-models/${PARAKEET}.tar.bz2" \
        | tar -xj -C build/models
fi
for f in encoder.int8.onnx decoder.int8.onnx joiner.int8.onnx tokens.txt; do
    cp "build/models/${PARAKEET}/${f}" ~/rpmbuild/SOURCES/
done

# ── Build ──────────────────────────────────────────────────────────────────────
# The omni repo is open (no credentials); see packaging/REPO.md.
for pkg in omni omni-git-plugin omni-wiki-plugin omni-search-plugin omni-comms-plugin omni-chat-plugin omni-auth-plugin omni-relay-plugin omni-accounting-plugin omni-backup; do
    echo "==> ${pkg} ${VERSION}-${RELEASE}"
    cp "packaging/${pkg}.spec" ~/rpmbuild/SPECS/
    rpmbuild -bb \
        --define "version ${VERSION}" \
        --define "release ${RELEASE}" \
        --define "dist %{nil}" \
        ~/rpmbuild/SPECS/${pkg}.spec
    RPM=$(ls ~/rpmbuild/RPMS/x86_64/${pkg}-${VERSION}-${RELEASE}.x86_64.rpm 2>/dev/null)
    [ -n "${RPM}" ] && cp "${RPM}" dist/ && echo "    -> dist/$(basename "${RPM}")"
done

echo ""
echo "==> Done. RPMs in dist/:"
ls -1 dist/*.rpm
