# omni RPM repo (GitHub Pages + GitHub releases, no VM)

A dnf repo is static files. Nothing runs on it. The pipeline:

```
build-rpm.sh  →  build-repo.sh  →  gh release create  →  workflow builds the index  →  dnf install omni
 (build box)      (signs)          (RPMs as assets)      (GitHub Pages)                (any EL10 box)

                                                          also publishes omni-release.rpm
                                                          at a fixed address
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
and the key are shipped by the `omni-release` package, which also defines the
PGDG, TimescaleDB and Doppler repositories with their keys (`packaging/omni-release/`).

The signing key stays on the build box. GitHub only ever sees signed RPMs.

## Per release (build box, Linux)

```bash
rm -f dist/*.rpm; rm -rf repo          # build-repo.sh takes everything in dist/
REL=$(git rev-list --count HEAD)
bash build-rpm.sh 0.1.3 "$REL"         # dist/*.rpm (all twelve RPMs, omni-release among them)
bash build-repo.sh                     # signs them into repo/el10/x86_64/
rpm -K repo/el10/x86_64/*.rpm          # each: digests signatures OK
gh release create "v0.1.3-$REL" repo/el10/x86_64/*.rpm \
  --repo Codega-dev/omni-rpms --title "0.1.3-$REL" --notes "omni 0.1.3-$REL"
```

Pass the version: with none, `build-rpm.sh` builds 0.1.0, which sorts below
what is already published.

## Install

```bash
dnf install https://codega-dev.github.io/omni-rpms/omni-release.rpm
dnf install omni
omni deploy <domain>
```

`omni-release.rpm` is always the newest signed `omni-release` of the indexed
releases: the publish workflow copies it to that fixed address after it has
checked every RPM's signature. The package defines the omni, PGDG, TimescaleDB
and Doppler repositories and requires `epel-release`; `omni` requires everything
else a server needs. `omni provision` converges the plugins from the open repo
(`dnf install -y <pkg>`). Servers
update themselves every hour (`omni-update.timer`, see "Automatic updates" in
`docs/kb/deployment.md`); by hand it is `dnf upgrade --refresh 'omni*'`.

## Rotation

- Signing key: `packaging/gen-signing-key.sh` (once; private key stays in the
  build-box keyring — back it up offline; public half is committed and shipped).

## Retention

`build-rpm.sh` ends by running `scripts/prune-rpmbuild.sh`, which keeps only
the three newest releases in `~/rpmbuild` (over all packages together) and
drops source archives of other versions; a prune failure warns but does not
fail the build. The index covers the newest three releases. Older releases stay on GitHub and
can be downloaded by hand; `dnf` no longer sees them. Deleting a release
rebuilds the index without it, which is how a bad build is withdrawn.
