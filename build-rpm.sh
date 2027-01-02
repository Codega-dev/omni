#!/usr/bin/env bash
# Build all twelve omni RPMs with rpmbuild (eleven x86_64 packages and the noarch omni-release).
# After every package is built and copied to dist/, scripts/prune-rpmbuild.sh
# keeps only the three newest releases in ~/rpmbuild (and drops stale source
# archives); a prune failure warns but does not fail the build.
#
# Prerequisites:
#   dnf install rpm-build gcc git, and the Go that go.mod names (dnf or go.dev)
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

# The one list of packages to build; scripts/prune-rpmbuild.sh sources the
# same file, so a package added here is pruned too.
# shellcheck source=scripts/packages.sh
. scripts/packages.sh

# The specs name golang as a build requirement, which rpmbuild looks up in the
# RPM database: a Go installed from go.dev is not there, and an older golang
# package beside it is not the one that builds. So the Go on PATH is checked
# here against go.mod, and rpmbuild runs with --nodeps.
GO_NEED=$(awk '$1 == "go" { print $2; exit }' go.mod)
GO_HAVE=$(go env GOVERSION | sed 's/^go//; s/ .*//')
if [ "$(printf '%s\n' "${GO_NEED}" "${GO_HAVE}" | sort -V | head -1)" != "${GO_NEED}" ]; then
    echo "error: omni needs Go ${GO_NEED}; the go on PATH is ${GO_HAVE}" >&2
    exit 1
fi

VERSION=${1:-0.1.0}
RELEASE=${2:-$(git rev-list --count HEAD)}

mkdir -p build/models dist ~/rpmbuild/{SOURCES,SPECS,BUILD,RPMS,SRPMS}

# ── Source tarballs ───────────────────────────────────────────────────────────
# One vendored snapshot reused for all eleven compiled packages.
echo "--> Creating vendored source snapshot"
TMPDIR=$(mktemp -d)
trap "rm -rf ${TMPDIR}" EXIT

rsync -a --exclude='.git/' --exclude='dist/' --exclude='build/' \
    --exclude='*.exe' --exclude='vendor/' \
    . "${TMPDIR}/omni-${VERSION}/"
# go.mod replaces glimmer with ../glimmer, and the wiki plugin's PDF pages also
# need ../ariadne and the search plugin ../umap, so the sibling checkouts have to
# sit beside the snapshot while vendoring. The tarballs carry only the vendored
# copies.
for sibling in glimmer ariadne umap; do
    ln -s "$(cd "../${sibling}" && pwd)" "${TMPDIR}/${sibling}"
done
( cd "${TMPDIR}/omni-${VERSION}" && go mod vendor )
# Each packaged plugin is its own Go module (plugins/<name>/go.mod with a
# replace to the repo root), so it needs its own vendor/ for the offline
# rpmbuild step. The rsync above excluded only the root vendor/.
for plug in git wiki search comms auth relay accounting chat warehouse; do
    ( cd "${TMPDIR}/omni-${VERSION}/plugins/${plug}" && go mod vendor )
done

for pkg in "${PACKAGES[@]}"; do
    [ "$pkg" = "omni-release" ] && continue
    tar -czf ~/rpmbuild/SOURCES/${pkg}-${VERSION}.tar.gz \
        -C "${TMPDIR}" \
        --transform "s|^omni-${VERSION}|${pkg}-${VERSION}|" \
        "omni-${VERSION}/"
done

# ── omni-release: plain files, no source tarball ──────────────────────────────
cp packaging/omni.repo packaging/RPM-GPG-KEY-omni packaging/omni-release/* ~/rpmbuild/SOURCES/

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

# ── Build ──────────────────────────────────────────────────────────────────────
# The omni repo is open (no credentials); see packaging/REPO.md.
echo "==> omni-release ${VERSION}-${RELEASE}"
cp packaging/omni-release.spec ~/rpmbuild/SPECS/
rpmbuild -bb --nodeps \
    --define "version ${VERSION}" \
    --define "release ${RELEASE}" \
    --define "dist %{nil}" \
    ~/rpmbuild/SPECS/omni-release.spec
cp ~/rpmbuild/RPMS/noarch/omni-release-${VERSION}-${RELEASE}.noarch.rpm dist/
echo "    -> dist/omni-release-${VERSION}-${RELEASE}.noarch.rpm"

for pkg in "${PACKAGES[@]}"; do
    [ "$pkg" = "omni-release" ] && continue
    echo "==> ${pkg} ${VERSION}-${RELEASE}"
    cp "packaging/${pkg}.spec" ~/rpmbuild/SPECS/
    rpmbuild -bb --nodeps \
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

# Last step: prune ~/rpmbuild to the three newest releases. A failure here
# warns only — the packages are built and in dist/ by now.
bash scripts/prune-rpmbuild.sh "${VERSION}" || \
    echo "warning: prune-rpmbuild failed; ~/rpmbuild left as-is" >&2
