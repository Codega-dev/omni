#!/usr/bin/env bash
# build-repo.sh — sign dist/*.rpm and lay them out as a dnf repo tree.
#
# No VM, no daemon: a dnf repo is static files (RPMs + repodata/). This runs
# on the BUILD box (same Linux host as build-rpm.sh). The signed RPMs are then
# published as a GitHub release of Codega-dev/omni-rpms, whose workflow builds
# the public index (see packaging/REPO.md); the index made here is for testing
# an install locally.
#
# Usage:
#   wsl bash build-repo.sh                  # signs (keyring must hold the key
#                                           #   from packaging/gen-signing-key.sh)
#   wsl bash build-repo.sh --no-sign        # unsigned (TLS + manifest only)
#   REPO_OUT=repo EL=10 bash build-repo.sh  # override output dir / el version
#
# Layout produced:
#   repo/el<EL>/x86_64/*.rpm
#   repo/el<EL>/x86_64/repodata/*
#   repo/el<EL>/x86_64/manifest.json   (name -> {file, sha256, version})
#
# manifest.json is the stopgap for the current B2-download provisioner: it can
# resolve "newest omni-git-plugin" without listing the bucket. Once the
# provisioner speaks dnf natively, the manifest stays as a human-readable index.
set -euo pipefail

if [ "$(uname -s)" != "Linux" ]; then
    echo "error: build-repo.sh must run on Linux" >&2
    echo "       wsl bash build-repo.sh" >&2
    exit 1
fi

cd "$(dirname "$0")"

SIGN=1
for arg in "$@"; do
    case "$arg" in
        --no-sign) SIGN=0 ;;
        --sign) SIGN=1 ;; # accepted for compatibility; signing is the default
        -h|--help)
            sed -n '2,/^set /p' "$0" | sed 's/^# \{0,1\}//'
            exit 0 ;;
        *) echo "unknown arg: $arg (try --no-sign)" >&2; exit 1 ;;
    esac
done

EL="${EL:-10}"                 # Rocky major version the RPMs were built for
REPO_OUT="${REPO_OUT:-repo}"   # repo tree root
DIST="${DIST:-dist}"
ARCHDIR="${REPO_OUT}/el${EL}/x86_64"

command -v createrepo_c >/dev/null || {
    echo "createrepo_c not found — installing (needs root)..." >&2
    if command -v dnf >/dev/null; then
        sudo dnf install -y createrepo_c
    else
        echo "FATAL: install createrepo_c first." >&2; exit 1
    fi
}

shopt -s nullglob
RPMS=( "${DIST}"/*.rpm )
[ "${#RPMS[@]}" -gt 0 ] || { echo "FATAL: no RPMs in ${DIST}/ — run build-rpm.sh first." >&2; exit 1; }

mkdir -p "${ARCHDIR}"

if [ "$SIGN" = 1 ]; then
    command -v rpmsign >/dev/null || {
        echo "rpmsign not found — sudo dnf install -y rpm-sign" >&2; exit 1
    }
    for rpm in "${RPMS[@]}"; do
        if rpm -K "$rpm" 2>/dev/null | grep -q 'digests signatures OK'; then
            echo "--> already signed: $(basename "$rpm")"
        else
            echo "--> signing $(basename "$rpm")"
            rpmsign --addsign "$rpm"
        fi
    done
else
    echo "--> unsigned mode (--no-sign): TLS + manifest is the integrity story."
    echo "    Default is signed — only skip this for throwaway test repos."
fi

echo "--> populating ${ARCHDIR}/"
for rpm in "${RPMS[@]}"; do
    cp -a "$rpm" "${ARCHDIR}/"
done

echo "--> createrepo_c ${ARCHDIR}"
createrepo_c --update "${ARCHDIR}"

echo "--> manifest.json"
python3 - "${ARCHDIR}" <<'EOF'
import hashlib, json, os, re, sys

archdir = sys.argv[1]
entries = {}
for fn in sorted(os.listdir(archdir)):
    if not fn.endswith(".rpm"):
        continue
    # name-version-release.arch.rpm — name may contain dashes, so split from the right.
    m = re.match(r"^(.*)-([^-]+)-([^-]+)\.([^.]+)\.rpm$", fn)
    if not m:
        print(f"  skip (unparseable): {fn}", file=sys.stderr)
        continue
    name, version, release, _ = m.groups()
    h = hashlib.sha256()
    with open(os.path.join(archdir, fn), "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    cur = entries.get(name)
    if cur is None or (version, release) > (cur["version"], cur["release"]):
        entries[name] = {"file": fn, "sha256": h.hexdigest(),
                         "version": version, "release": release}
with open(os.path.join(archdir, "manifest.json"), "w") as f:
    json.dump(entries, f, indent=2, sort_keys=True)
    f.write("\n")
print(f"  {len(entries)} package(s)")
EOF

echo ""
echo "==> repo ready in ${ARCHDIR}/"
ls -1 "${ARCHDIR}" | head -20
echo ""
echo "Publish (see packaging/REPO.md):"
echo "  gh release create v<version>-<release> ${ARCHDIR}/*.rpm --repo Codega-dev/omni-rpms"
