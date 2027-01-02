# Shared list of the packages build-rpm.sh builds. Sourced by both
# build-rpm.sh and scripts/prune-rpmbuild.sh, so a package added here is
# built and pruned alike. The last entry, omni-release, is the noarch
# package; the rest are x86_64.
PACKAGES=(
    omni
    omni-git-plugin
    omni-wiki-plugin
    omni-search-plugin
    omni-comms-plugin
    omni-chat-plugin
    omni-auth-plugin
    omni-relay-plugin
    omni-accounting-plugin
    omni-warehouse-plugin
    omni-backup
    omni-release
)
