#!/usr/bin/env bash
# prune-rpmbuild.sh — keep the three newest releases in an rpmbuild tree.
#
# Usage: prune-rpmbuild.sh <version> [rpmbuild folder, default ~/rpmbuild]
#
# Packages and source archives are matched by whole name built from the
# shared package list in scripts/packages.sh (sourced below). RPMs are
# grouped by release (version-release, ordered numerically) over all
# packages together; only the three newest releases are kept. Source
# archives of versions other than <version> are removed. Files and
# folders that do not match a listed package are left alone. Only
# regular files are deleted, never folders.
#
# If no package of the given version is present, nothing is deleted
# and the script exits non-zero. When something is removed, exactly
# one summary line is printed; when nothing is removed, nothing is
# printed.
set -euo pipefail

if [ "${1:-}" = "" ]; then
    echo "usage: $0 <version> [rpmbuild folder]" >&2
    exit 1
fi
VERSION="$1"
RPMBUILD="${2:-$HOME/rpmbuild}"

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
# shellcheck source=packages.sh
. "${SCRIPT_DIR}/packages.sh"

# padded numeric key for a dotted version, e.g. 0.1.17 -> 0000000000.0000000001.0000000017
version_key() {
    local IFS='.'
    local part key=""
    local -a parts
    read -ra parts <<< "$1"
    for part in "${parts[@]}"; do
        [ -n "$key" ] && key="${key}."
        printf -v part '%010d' "$((10#$part))" 2>/dev/null || part="0000000000"
        key="${key}${part}"
    done
    printf '%s' "$key"
}

# Parse a file name against the package list. On a match, sets
# P_PKG, P_VERSION, P_RELEASE (numeric release, .el10.el10 etc. dropped)
# and P_KEY (sortable release key). Returns non-zero otherwise.
parse_rpm() {
    local name="$1" pkg rest ver relpart
    local -a suffix
    case "$name" in
        *.x86_64.rpm) rest="${name%.x86_64.rpm}" ;;
        *.noarch.rpm) rest="${name%.noarch.rpm}" ;;
        *) return 1 ;;
    esac
    for pkg in "${PACKAGES[@]}"; do
        case "$rest" in
            "${pkg}"-*)
                local tail="${rest#"${pkg}-"}"
                ver="${tail%%-*}"
                relpart="${tail#*-}"
                [ "$ver" = "$tail" ] && continue
                # version: dotted numbers only; release starts with digits
                case "$ver" in ''|*[!0-9.]*|.*|*.|*..*) continue ;; esac
                rel="${relpart%%.*}"
                case "$rel" in ''|*[!0-9]*) continue ;; esac
                P_PKG="$pkg"; P_VERSION="$ver"; P_RELEASE="$rel"
                P_KEY="$(version_key "$ver")|$(printf '%010d' "$((10#$rel))")"
                return 0
                ;;
        esac
    done
    return 1
}

# Collect every matching RPM, keyed by release, and remember whether
# the given version is present at all.
declare -A SEEN_KEY=()   # release key -> "version-release" label
declare -A FILES=()      # release key -> newline list of paths
FOUND_VERSION=0
for arch_dir in "$RPMBUILD/RPMS/x86_64" "$RPMBUILD/RPMS/noarch"; do
    [ -d "$arch_dir" ] || continue
    for path in "$arch_dir"/*.rpm; do
        [ -f "$path" ] || continue
        parse_rpm "$(basename "$path")" || continue
        if [ "$P_VERSION" = "$VERSION" ]; then FOUND_VERSION=1; fi
        SEEN_KEY["$P_KEY"]="${P_VERSION}-${P_RELEASE}"
        FILES["$P_KEY"]="${FILES["$P_KEY"]:-}${path}"$'\n'
    done
done

if [ "$FOUND_VERSION" != "1" ]; then
    echo "prune-rpmbuild: no package for version ${VERSION} in ${RPMBUILD}; deleting nothing" >&2
    exit 1
fi

# Three newest release keys, ascending.
mapfile -t ALL_KEYS < <(printf '%s\n' "${!SEEN_KEY[@]}" | sort)
KEEP=()
if [ "${#ALL_KEYS[@]}" -gt 3 ]; then
    KEEP=("${ALL_KEYS[@]: -3}")
else
    KEEP=("${ALL_KEYS[@]}")
fi
declare -A KEEP_SET=()
for k in "${KEEP[@]}"; do KEEP_SET["$k"]=1; done

removed=0
freed=0
failures=0

for k in "${ALL_KEYS[@]}"; do
    [ -n "${KEEP_SET[$k]:-}" ] && continue
    while IFS= read -r path; do
        [ -n "$path" ] || continue
        size=$(stat -c %s -- "$path" 2>/dev/null || echo 0)
        if rm -f -- "$path" 2>/dev/null; then
            removed=$((removed + 1))
            freed=$((freed + size))
        else
            echo "warning: prune-rpmbuild: could not remove $path" >&2
            failures=$((failures + 1))
        fi
    done <<< "${FILES[$k]}"
done

# Source archives of other versions, for listed packages only.
if [ -d "$RPMBUILD/SOURCES" ]; then
    for path in "$RPMBUILD/SOURCES"/*.tar.gz; do
        [ -f "$path" ] || continue
        name="$(basename "$path")"
        for pkg in "${PACKAGES[@]}"; do
            case "$name" in
                "${pkg}"-*.tar.gz)
                    ver="${name#"${pkg}-"}"
                    ver="${ver%.tar.gz}"
                    case "$ver" in ''|*[!0-9.]*|.*|*.|*..*) continue 2 ;; esac
                    [ "$ver" = "$VERSION" ] && break
                    size=$(stat -c %s -- "$path" 2>/dev/null || echo 0)
                    if rm -f -- "$path" 2>/dev/null; then
                        removed=$((removed + 1))
                        freed=$((freed + size))
                    else
                        echo "warning: prune-rpmbuild: could not remove $path" >&2
                        failures=$((failures + 1))
                    fi
                    break
                    ;;
            esac
        done
    done
fi

if [ "$failures" != "0" ]; then
    exit 1
fi

if [ "$removed" != "0" ]; then
    kept_labels=()
    for k in "${KEEP[@]}"; do kept_labels+=("${SEEN_KEY[$k]}"); done
    printf 'prune-rpmbuild: removed %s package(s), freed %s bytes, kept releases: %s\n' \
        "$removed" "$freed" "$(IFS=' '; echo "${kept_labels[*]}")"
fi
