# omni RPM repo (open B2, no VM)

A dnf repo is static files. Nothing runs on it. The pipeline:

```
build-rpm.sh  →  build-repo.sh  →  b2 sync  →  dnf install omni
 (build box)      (build box)      (B2)         (any Rocky box)
```

Bucket: `omni-rpms` (**public**), S3 endpoint `s3.us-east-005.backblazeb2.com`.
Layout: `el10/x86_64/*.rpm + repodata/ + manifest.json` (el9 parallel when needed).

No credentials in `omni.repo`: the bucket is public and RPMs are verified by
GPG (`gpgcheck=1` with the shipped `RPM-GPG-KEY-omni`). `packaging/omni.repo`
installs world-readable (`0644`); `rpm --import` runs in `%post`.

The upload key (list/read/write/delete on `omni-rpms`) lives in the build-box
env only and never ships to clients.

## Per release (build box, Linux)

```bash
bash build-rpm.sh            # dist/*.rpm (all ten RPMs)
bash build-repo.sh           # signs + repo/el10/x86_64/{*.rpm,repodata/,manifest.json}
```

Upload (upload key in env — never committed):

```bash
export B2_APPLICATION_KEY_ID=<upload-keyID> B2_APPLICATION_KEY=<upload-appkey>
b2 sync --replaceNewer repo/el10/x86_64/ b2://omni-rpms/el10/x86_64/
```

`--replaceNewer` makes re-uploads safe: `createrepo_c --update` regenerates
metadata, old NEVRAs are never overwritten (each build is a new version-release).

## Test from a throwaway (never prod for the first run)

Podman Rocky container or a droplet you destroy:

```bash
sudo cp packaging/RPM-GPG-KEY-omni /etc/pki/rpm-gpg/
sudo cp packaging/omni.repo /etc/yum.repos.d/omni.repo
sudo chmod 644 /etc/yum.repos.d/omni.repo
sudo rpm --import /etc/pki/rpm-gpg/RPM-GPG-KEY-omni
sudo dnf makecache --repo omni
sudo dnf install -y omni omni-backup
```

`cloud-init.sh` does the same on every bare box: install the key + repo file,
then `dnf install -y omni omni-backup`. `omni provision` converges the rest
from the open repo (`dnf install -y <pkg>`).

## Rotation

- Signing key: `packaging/gen-signing-key.sh` (once; private key stays in the
  build-box keyring — back it up offline; public half is committed and shipped).
- Bucket access: the bucket is public; to restrict, make it private and
  re-introduce `username=`/`password=` (not currently used).

## Retention

```bash
repomanage --keep 3 --old repo/el10/x86_64 | xargs rm -f
createrepo_c --update repo/el10/x86_64
b2 sync --replaceNewer repo/el10/x86_64/ b2://omni-rpms/el10/x86_64/
```

## What this does NOT change (yet)

The golden-image flow still bakes the RPMs at build time; per-customer
droplets boot from the `omni-golden-*` snapshot and `omni provision` converges
plugins from the open repo. See [Deployment](../docs/kb/deployment.md) for the
per-customer `deploy.sh` workflow (`CUSTOMER`, `DOMAIN`, `RESERVED_IP`) and
[Configuration](../docs/kb/configuration.md) for the strict `.ini` vs Doppler
split (`DOMAIN`/`CERTBOT_EMAIL`/`GOOGLE_OAUTH_CLIENT_ID` in `omni.ini`).
