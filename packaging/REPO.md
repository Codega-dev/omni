# omni RPM repo (GitHub Pages + GitHub releases, no VM)

A dnf repo is static files. Nothing runs on it. The pipeline:

```
build-rpm.sh  →  build-repo.sh  →  gh release create  →  workflow builds the index  →  dnf install omni
 (build box)      (signs)          (RPMs as assets)      (GitHub Pages)                (any EL10 box)
```

The public repository `Codega-dev/omni-rpms` holds the publish workflow and the
public key; no RPM is ever committed to it. Each release carries the signed
RPMs of one build. On every release its workflow runs `createrepo_c` over the
newest three releases and publishes only the index to
`https://codega-dev.github.io/omni-rpms/el10/x86_64/`; each package entry in the
index points at the release asset. Pages caps a site at 1 GB and the chat
plugin's speech model alone is about half of that, so the RPMs stay off it.

No credentials in `omni.repo`: the repo is public and RPMs are verified by
GPG (`gpgcheck=1` with the shipped `RPM-GPG-KEY-omni`). `packaging/omni.repo`
installs world-readable (`0644`).

The signing key stays on the build box. GitHub only ever sees signed RPMs.

## Per release (build box, Linux)

```bash
rm -f dist/*.rpm; rm -rf repo          # build-repo.sh takes everything in dist/
REL=$(git rev-list --count HEAD)
bash build-rpm.sh 0.1.3 "$REL"         # dist/*.rpm (all ten RPMs)
bash build-repo.sh                     # signs them into repo/el10/x86_64/
rpm -K repo/el10/x86_64/*.rpm          # each: digests signatures OK
gh release create "v0.1.3-$REL" repo/el10/x86_64/*.rpm \
  --repo Codega-dev/omni-rpms --title "0.1.3-$REL" --notes "omni 0.1.3-$REL"
```

Pass the version: with none, `build-rpm.sh` builds 0.1.0, which sorts below
what is already published.

## Install

```bash
sudo curl -fsSo /etc/pki/rpm-gpg/RPM-GPG-KEY-omni https://codega-dev.github.io/omni-rpms/RPM-GPG-KEY-omni
sudo rpm --import /etc/pki/rpm-gpg/RPM-GPG-KEY-omni
sudo curl -fsSo /etc/yum.repos.d/omni.repo https://codega-dev.github.io/omni-rpms/omni.repo
sudo dnf install -y omni omni-backup
```

PostgreSQL 18 and TimescaleDB come from their own repos; `cloud-init.sh` adds
them, then does the same install on every bare box. `omni provision` converges
the rest from the open repo (`dnf install -y <pkg>`). A routine update is
`sudo dnf upgrade --refresh 'omni*'`.

## Rotation

- Signing key: `packaging/gen-signing-key.sh` (once; private key stays in the
  build-box keyring — back it up offline; public half is committed and shipped).

## Retention

The index covers the newest three releases. Older releases stay on GitHub and
can be downloaded by hand; `dnf` no longer sees them. Deleting a release
rebuilds the index without it, which is how a bad build is withdrawn.

## What this does NOT change (yet)

The golden-image flow still bakes the RPMs at build time; per-customer
droplets boot from the `omni-golden-*` snapshot and `omni provision` converges
plugins from the open repo. See [Deployment](../docs/kb/deployment.md) for the
per-customer `deploy.sh` workflow (`CUSTOMER`, `DOMAIN`, `RESERVED_IP`) and
[Configuration](../docs/kb/configuration.md) for the strict `.ini` vs Doppler
split (`DOMAIN`/`CERTBOT_EMAIL`/`GOOGLE_OAUTH_CLIENT_ID` in `omni.ini`).
