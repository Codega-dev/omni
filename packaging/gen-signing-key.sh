#!/usr/bin/env bash
# gen-signing-key.sh — create the RPM signing keypair (run once, on the
# build box, not on prod). The private key stays on the build box / CI;
# only the public key is committed and shipped in the omni RPM.
#
# Usage:  bash packaging/gen-signing-key.sh "omni <you@domain>"
#
# Output: packaging/RPM-GPG-KEY-omni (public, commit this)
#         private key remains in the local GPG keyring — back it up offline.
#
# After generating: uncomment the gpgkey line + flip gpgcheck to 1 in
# packaging/omni.repo (see REPO.md stage 2).
set -euo pipefail

NAME="${1:-omni <omni@localhost>}"

if [ -f packaging/RPM-GPG-KEY-omni ]; then
    echo "packaging/RPM-GPG-KEY-omni already exists — refusing to overwrite." >&2
    echo "Delete it explicitly if you really want a new keypair (and re-sign everything)." >&2
    exit 1
fi

# No passphrase: rpm-sign must run unattended in CI. Protect the build
# box instead; the key only signs, it decrypts nothing.
gpg --batch --gen-key <<EOF
Key-Type: eddsa
Key-Curve: ed25519
Key-Usage: sign
Subkey-Type: ecdh
Subkey-Curve: cv25519
Subkey-Usage: encrypt
Name-Real: ${NAME}
Expire-Date: 0
%no-protection
%commit
EOF

# Export the public half in rpm-importable (ASCII-armored) form.
gpg --armor --export "${NAME}" > packaging/RPM-GPG-KEY-omni
echo "wrote packaging/RPM-GPG-KEY-omni — commit it, then wire it per REPO.md."

# Tell rpmbuild/rpmsign which key to use (idempotent append).
if ! grep -qs '%_gpg_name' ~/.rpmmacros 2>/dev/null; then
    echo "%_gpg_name ${NAME}" >> ~/.rpmmacros
    echo "appended %_gpg_name to ~/.rpmmacros"
fi
