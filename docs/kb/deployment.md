# Deployment

omni ships as a per-customer appliance: one Rocky 10 server per customer, one
domain per server, and a restore from the B2 backup whenever a new server comes
up empty. The "one self-migrating binary" bet from [Philosophy](philosophy.md)
is what makes this work: there is no migration step to sequence and no
app-versus-database version coordination. Install the RPM, run one command,
and the server brings the database up to its schema and serves. Docker is
covered below; the appliance itself never uses it.

## Deploying a server

One way, on a fresh Rocky 10 box with a public IPv4 address, as root:

```sh
dnf install https://codega-dev.github.io/omni-rpms/omni-release.rpm
dnf install omni
omni deploy omni-test.codega.io
```

Or hands-off, as DigitalOcean user data:

```yaml
#cloud-config
write_files:
  - path: /etc/omni/doppler.token
    permissions: "0600"
    content: dp.st.xxx
runcmd:
  - dnf install -y https://codega-dev.github.io/omni-rpms/omni-release.rpm
  - dnf install -y omni
  - omni deploy omni-test.codega.io
```

`omni-release` carries the dnf repositories (omni, PGDG, TimescaleDB, Doppler;
EPEL comes with `epel-release`) and their signing keys. `omni` requires
everything a server needs: `omni-backup`, PostgreSQL 18, TimescaleDB,
pgvector, certbot with its DigitalOcean DNS plugin, the Doppler CLI,
firewalld, nftables and dnf-automatic.

`omni deploy <domain>` takes exactly one argument and no options. The domain
is a lower-case host name with a dot, such as `omni-test.codega.io`, in a DNS
zone of the DigitalOcean account that `DO_API_TOKEN` belongs to. It prints one
progress line per step, in this order:

1. Checks that it runs as root and that the domain is well formed.
2. Refuses if the box was already deployed under another domain
   (`/etc/omni/deployed-domain` records it). The domain scopes the backups, so
   a box serves one domain for life.
3. Reads the Doppler token from `/etc/omni/doppler.token`, or asks for it with
   the input hidden and saves it there (root, mode 0600). The token is never
   printed, logged, or passed in a command line.
4. Closes the cloud metadata address, before anything of omni's starts (see
   below).
5. Downloads the secrets from Doppler and stops with one message naming every
   required name that is missing (the table in
   [Doppler inventory](../../packaging/doppler-inventory.md)). Then it asks
   Backblaze about each key pair and stops, naming the Doppler secret, when a
   key is rejected, is not limited to exactly one bucket, lacks
   `listBuckets`, `listFiles`, `readFiles`, `writeFiles` or `deleteFiles`, or
   when both keys are for the same bucket.
6. Writes `OAUTH_REDIRECT_BASE`, `OAUTH_ALLOWED_REDIRECTS`, `B2_BUCKET`,
   `B2_REGION` (both from the files key) and, when Doppler has it,
   `GOOGLE_OAUTH_CLIENT_ID` into `/etc/omni/omni.ini`, keeping every other
   line and comment; scopes `backup.ini` to `backups/<domain>` and sets its
   `B2_BACKUP_BUCKET` from the backup key.
7. Creates the DNS A record for the domain, pointing at the server's public
   IPv4 address (from the DigitalOcean metadata service, else the outbound
   interface). It never changes or deletes a record: an A, AAAA or CNAME for
   that name that points anywhere else stops the deploy, because it may be a
   live server that shares the backup folder.
8. Enables firewalld with `http` and `https` allowed (ssh stays as it is) and
   keeps automatic updates on: the distribution's security updates, and
   every new omni release (see "Automatic updates" below).
9. Adds swap when the box has none: a 2 GB `/swapfile` (see below). A box that
   already has any active swap is left alone.
10. Enables `omni.target` and restarts `omni-provision.service`, waiting until
    the server answers.
11. Checks `https://<domain>/metrics` against this box, verifying the
    certificate for the domain, so DNS does not have to have spread yet.
12. Prints the next steps: the Google redirect URI to register, how to become
    the administrator and allow sign-up, and the MCP URL.

Every step is safe to run again: after a failure, fix the cause and run the same
command. A failing step is named in the error; the provisioner's log is
`journalctl -u omni-provision`.

### Swap and memory limits

DigitalOcean droplets have no swap, and the first server has 1 vCPU and 2 GB.
Step 9 creates a 2 GB `/swapfile` only when `/proc/swaps` lists nothing. The file
is allocated with `dd` (not `fallocate`: swap needs a file with no holes, and
XFS does not promise that for `fallocate`), is mode 0600 from the moment it
exists, is built as `/swapfile.omni-new` and renamed to `/swapfile` only after
`mkswap`, so a run interrupted at any point is repaired by running it again.
With SELinux on, `restorecon` labels it (`etc_runtime_t`; `swapon` needs no
special label because it runs as an unconfined domain, including the `fsadm_t`
domain systemd uses for the fstab swap unit at boot). One line is added to
`/etc/fstab`, once.

The memory limits are shares of physical memory, so they scale with the
machine: `omni.slice` has `MemoryHigh=65%` and `MemoryMax=75%` for the whole
stack, and `omni.service` has `MemoryHigh=45%`, `MemoryMax=60%` and
`GOMEMLIMIT=640MiB` (a measured peak of the server was 609 MB). The plugin
units keep their own fixed limits.

### Automatic updates

`omni-update.timer` runs `dnf -y --refresh upgrade 'omni*'` every hour, so a
published release is live on every server within about 70 minutes. A running
service restarts when its package is upgraded, which takes the server away for a
few seconds. `omni deploy` turns the timer on. On a server deployed before the
timer existed:

```sh
systemctl enable --now omni-update.timer
```

Publishing a release is therefore what puts it live; merging to main is not.
There is no automatic way back: withdraw a bad release (see
[the package repository](../../packaging/REPO.md)) and publish a fixed one with
a higher number.

- Update now: `systemctl start omni-update.service`
- See what it did: `journalctl -u omni-update`, `dnf history`
- Stay on this version: `systemctl disable --now omni-update.timer`

`dnf-automatic` still installs the distribution's security updates each morning.
It never picks up omni releases, because it takes only what a repository marks
as a security fix.

### Distro-specific code

Package install, the PostgreSQL layout, the firewall, and automatic security
updates differ by distro and live in `_rpm.go` files (`deploy_rpm.go`,
`provision_rpm.go`, `pglayout_rpm.go`, and `pgbin_rpm.go` in omni-backup),
each starting with `//go:build !deb`. The shared code calls plain functions
(`installPackage`, `openWebPorts`, `enableSecurityUpdates`,
`initPostgresCluster`). A Debian port adds `_deb.go` files tagged `deb` with
the same names; none exist, and `go build -tags deb ./cmd/omni` fails on the
undefined names, which is the porting list.

### The cloud metadata guard

On DigitalOcean the user data that carries the Doppler token is served at
`169.254.169.254` to any local process. `omni-metadata-guard.service` loads an
nftables rule in its own table, `omni_metadata_guard`, that rejects traffic to
that address from every uid but root. `omni deploy` enables and starts it
before it reads the Doppler config, and `omni.service`,
`omni-provision.service` and every plugin unit are ordered after it, so no
plugin starts without it. Because the rule is in its own table, firewalld
reloads leave it alone. It survives reboots (the unit is enabled), and the
deploy fails if the unit does not start.

### Running from cloud-init

`omni deploy` may run inside cloud-init's `runcmd`, which is part of
`cloud-final`. No omni unit is ordered after `cloud-init.target` or
`cloud-final`, so starting the stack from there cannot wait on itself; a test
(`TestUnitsDoNotWaitOnCloudInit`) keeps it that way. `omni-provision.service`
is `RemainAfterExit`, so a rerun uses `restart`, not `start`.

Every tunable and per-customer setting belongs in `.ini` files
(`/etc/omni/*.ini`); Doppler holds secrets only.

## PostgreSQL 18 (PGDG)

The appliance runs **PostgreSQL 18 from the PostgreSQL project's repository
(PGDG)**, with **TimescaleDB from Timescale's repository** and **pgvector from
PGDG** — never the distro AppStream PostgreSQL. PGDG's layout differs from the
old distro one, and every part of the packaging assumes it:

| Piece | PGDG 18 value | Old distro 16 value |
|---|---|---|
| Server / contrib packages | `postgresql18-server`, `postgresql18-contrib` | `postgresql-server`, `postgresql-contrib` |
| Client package (`pg_dump`/`psql`/`pg_restore`) | `postgresql18` | `postgresql` |
| TimescaleDB | `timescaledb-2-postgresql-18`, `timescaledb-2-loader-postgresql-18` (Timescale repo, >= 2.32.0) | source-built 2.17.2 |
| pgvector | `pgvector_18` (PGDG, >= 0.8.0) | — (the distro 0.6.2 is too old for search) |
| pgBackRest | `pgbackrest` (PGDG 2.60) — WAL archiving and base backups to B2 over S3 | — |
| Binaries | `/usr/pgsql-18/bin` | `/usr/bin` |
| Data dir | `/var/lib/pgsql/18/data` | `/var/lib/pgsql/data` |
| initdb | `/usr/pgsql-18/bin/postgresql-18-setup initdb` | `postgresql-setup --initdb` |
| systemd unit | `postgresql-18.service` | `postgresql.service` |

Repos (defined by `omni-release`, with their keys shipped beside them):

- PGDG: the `pgdg-common` and `pgdg18` sections of the project's own
  `pgdg-redhat-all.repo` (`omni-pgdg.repo`).
- Timescale: packagecloud's `timescale/timescaledb` repository
  (`omni-timescaledb.repo`).
- Doppler: Doppler's package repository (`omni-doppler.repo`).
- EPEL, through `epel-release`.

On EL10, AppStream also ships `postgresql18-*` packages (distro layout). The
PGDG sections carry the project's own `priority=1`, which makes dnf take
PostgreSQL from PGDG whatever the versions: a package is only considered from
the best-priority repository that has it.

In code, `cmd/omni/pglayout.go` is the one place that names this layout:
provision, the RPM `%post` scripts and the backup agent all build from it.
`omni-backup` resolves `pg_dump` / `psql` / `pg_restore` from
`/usr/pgsql-18/bin` first and falls back to `$PATH` — a dump from an older
client against the 18 server fails, so the PGDG client is required.

### Upgrading a box from the distro PostgreSQL 16

Boxes built before this change run the distro PostgreSQL 16 at
`/var/lib/pgsql/data` under the `postgresql` unit. `omni provision` detects
that state — a populated old data dir with no `/var/lib/pgsql/18/data`
cluster — and stops with an error instead of initdb'ing an empty 18 cluster
beside the live 16 one. Upgrade in place:

1. **Backup.** Take a fresh `omni-backup` dump and confirm it uploaded
   (`GET /health/backup` is green, or look for a new object under
   `backups/<domain>/db/` in B2). A rollback needs this dump.
2. **Update TimescaleDB on 16** to the version packaged for 18 (>= 2.32.0):
   the 18 cluster must read the upgraded format. Run
   `ALTER EXTENSION timescaledb UPDATE;` on every database that has it, then
   verify with `\dx`.
3. **Install PGDG 18 + packages** — `postgresql18-server`,
   `postgresql18-contrib`, `postgresql18`,
   `timescaledb-2-postgresql-18`, `timescaledb-2-loader-postgresql-18`,
   `pgvector_18` — with the repos above. Do not start the 18 unit yet.
4. **initdb** the 18 cluster with the old cluster's encoding, locale and
   checksum setting (read `server_encoding`, `lc_collate` and
   `data_checksums` on 16 first):
   `/usr/pgsql-18/bin/postgresql-18-setup initdb`, passing `--encoding`,
   `--locale` or `--data-checksums` explicitly when the old cluster is
   non-default.
5. **`pg_upgrade` in copy mode** (`--link` is faster but destroys the old
   cluster as a rollback target; copy keeps it):
   `/usr/pgsql-18/bin/pg_upgrade --old-bindir=/usr/bin
   --new-bindir=/usr/pgsql-18/bin --old-datadir=/var/lib/pgsql/data
   --new-datadir=/var/lib/pgsql/18/data`.
6. **Switch units**: `systemctl stop postgresql; systemctl disable postgresql`,
   carry over any `postgresql.conf` tunings (keeping
   `shared_preload_libraries = 'timescaledb'`), then
   `systemctl enable --now postgresql-18`.
7. **Verify**: `systemctl start omni-provision` converges cleanly,
   `/health/backup` is green, and the app serves. Run `ANALYZE` and the
   TimescaleDB post-upgrade checks.
8. **Rollback**: stop `postgresql-18`, re-enable and start `postgresql` — the
   16 cluster is untouched in copy mode — or restore the step-1 dump over a
   fresh box.

Once the 18 cluster has taken several good backups, remove the old 16
packages and the `postgresql` unit.

## Docker (Compose, for self-hosting and evaluation only)

The appliance never uses Docker: it stays an RPM + systemd stack. But
self-hosters and evaluators will ask for `docker compose up`, and `ops/`
is that path — a Compose stack that mirrors the roster, with every
container a dumb restarter. See `ops/README.md` (operator page).

The mapping is one-to-one and that is the point: one process per unit is
one process per container; `Restart=on-failure` is `restart:
unless-stopped`; `After=` is `depends_on`; a sysusers entry is a
container `user:`; the roster drop-in directory is the same directory
inside the image. Nothing privileged is needed once the server enforces
`enabled` and `approved` at the register frame: there is no converger and
no `dnf install` path — adding a plugin is adding a service. The
peer-checked bootstrap socket works across containers on one host because
`SO_PEERCRED` reports the kernel uid and the image's `/etc/passwd` turns
that uid into the plugin's user name.

What the Compose path trades away relative to the appliance:

- No converger: the plugins page Enable/Disable and Approve/Reject still
  take effect at the register frame (a disabled plugin stays resident and
  dark); Restart/Kill relies on Compose restarting the exited process.
- No RPM: `ops/Dockerfile` bakes the same binaries, schema seed,
  drop-ins and inis at the same paths, but upgrades are `docker build` +
  `up -d`, not `dnf upgrade`.
- No B2 backup agent: state survives in named volumes; there is no
  off-host restore.
- TLS is terminated by whatever fronts the stack, not by the server's
  certbot flow.

And the one rule the appliance gets from sysusers, Compose gets by hand:
the `user:` of each plugin service must match the uid table at the top
of `ops/Dockerfile` (10000 for `omni-app`, then 10001… in `plugins.d`
name order), or the server's bootstrap check refuses the plugin.

## What the RPM installs

Everything is FHS — there is no `/opt`.

| Path | Contents |
|---|---|
| `/usr/bin/omni` | the server |
| `/usr/bin/omni-backup` | the backup agent |
| `/usr/bin/omni-git-plugin`, `-wiki-plugin`, `-search-plugin`, `-comms-plugin`, `-chat-plugin`, `-auth-plugin`, `-relay-plugin`, `-accounting-plugin` | bundled plugins |
| `/usr/share/omni/schema/*.dsl` | schema **seed** (the DB is authoritative after first boot) |
| `/usr/share/omni/metadata-guard.nft`, `omni-metadata-guard.service` | the cloud metadata guard |
| `/etc/omni/omni.ini` | non-sensitive config (`%config noreplace`) |
| `/etc/omni/backup.ini` | backup agent config (`B2_PREFIX = backups/<domain>` per customer) |
| `/var/lib/omni` | server state — including `apps/`, where published web app versions are staged and served from ([Web apps](web-apps.md)) |

On install, the RPM `%post` creates the `omni-app` Postgres role and `omni` database
when Postgres is running (owned by it, with the `ltree` extension and a peer-auth line in `pg_hba.conf`),
enables `omni.target`, and points at `omni deploy`. `omni provision` does the same on
a bare box, then self-migrate applies the schema, bootstrap seeds the auth tables, and
plugin API keys are issued.

## The first operator

A fresh server has no users. Name the first operator from the host after
the server has started once — install the RPM, start the server, run the
command, sign in:

```sh
sudo -u omni-app /usr/bin/omni admin grant --email you@yourdomain
```

`omni deploy` prints this command with the right paths when it finishes. A
sign-in method (an identity provider connection) must be configured for
the operator to sign in — the command names who may become an admin, the
connection proves they are them. The same command is the way back in when
every admin has lost access. See
[Auth & identity](auth-and-identity.md#operators) for what the command does
in each case, and why an operator's account is as strong as the weakest
sign-in method enabled for that address.

### When the first sign-in answers "internal error"

On a new box whose sign-in comes from the auth plugin, it does. The plugin may not
read or create accounts until its access request is approved, approving takes a
signed-in person, and nobody can sign in. The server's log says `auth.resolve: …
not authorized to read OAuthIdentities`. Until that is changed, the host makes the
first approver. Every command runs as above, with `sudo -u omni-app /usr/bin/omni`:

1. `omni admin grant --email you@yourdomain`, for your own later sign-in.
2. `omni service-account --email setup@localhost --group system --role system_admin`
   prints a key. A service account may not approve requests; it is needed only to
   make a person: with its key, `POST /query` with
   `mutation { createUsers(input: {email: "first@yourdomain"}) { id } }`.
3. `omni admin grant --email first@yourdomain`, then
   `omni apikey --email first@yourdomain`, which prints that person's key.
4. With that key, approve the auth plugin. Read its row and its request:
   `{ plugins { name proposedSchema } accessRequests { id title state { name } } groupRoles { id name } }`.
   Then `POST /schema/apply {"fragment": "auth", "dsl": <its proposedSchema>}` and
   `POST /accessrequests/approve {"id": <"Plugin auth needs permissions">, "mode": "extend_role", "role_id": <the role plugin:auth>}`.
5. Sign in as yourself, and disable both helpers:
   `mutation { updateUsers(id: "…", input: {disabled: true}) { id } }`.

Do not use your own address for `first@yourdomain`. An account made this way is
linked to no identity, and the auth plugin never links a member of the root group by
email, so you could not sign in to it.

Every other plugin is approved the same way, from your own account. `TestWikiE2E`
(`cmd/omni/wikie2e_setup_test.go`) runs these steps on an empty database.

## systemd: the target and the units

`omni.target` is the single enable point. Enabling it pulls in only the
provisioner, which brings up Postgres, restore, the server, and the plugin
roster imperatively and in order — so nothing else auto-starts at boot.

```ini
[Unit]
Description=Omni stack (server and plugins)
Documentation=https://github.com/techcyte/garnish/tree/main/codegen/packaging
# Single enable point for the appliance. Enabling this target pulls in ONLY the
# provisioner, which brings up Postgres, restore, the server, and the plugin
# roster imperatively and in order — so nothing else auto-starts at boot.
Wants=omni-provision.service

[Install]
WantedBy=multi-user.target
```

All stack units are static: `omni.service` and each `omni-*-plugin.service`
are started by `omni-provision.service` from the plugins roster, never
enabled directly. Every stack unit sets `Restart=on-failure` with its own
`RestartSec` and `StartLimitIntervalSec=0`: systemd's default start limit
(five starts in ten seconds) would otherwise strand every colocated plugin
across a slow server restart, so restarts stay unbounded and `Restart=`
covers crashes only — the SDK reconnects on its own and bootstrap retries
until the server answers.

The server unit, `omni.service`:

```ini
[Service]
ExecStart=/usr/bin/omni
User=omni-app
Group=omni-app
Restart=on-failure
RestartSec=2s
After=network-online.target postgresql-18.service
AmbientCapabilities=CAP_NET_BIND_SERVICE   # bind :443 without root
ProtectSystem=strict
ReadOnlyPaths=/usr/share/omni /etc/omni /var/lib/omni-backup
ReadWritePaths=/var/lib/omni /run/omni-backup
```

The backup socket lives at `/run/omni-backup/omni-backup.sock` — inside a
directory that exists from boot (tmpfiles), so `omni.service` allows the
directory instead of a socket file that may not exist yet, survives agent
restarts without a stale file bind-mount, and never races the bind.

`omni-backup.service` is `Type=notify` and ordered `Before=omni.service` — it sends
`READY=1` only after its startup database-restore check completes, so the server
always starts against a consistent database.

### A new server's restore order

On a new server, `omni provision` first runs `initdb` and starts
PostgreSQL, then starts `omni-backup`, which restores before reporting
READY. On an empty database the order is:

1. **pgBackRest first.** If pgBackRest is present, the agent renders its
   config, stops the PostgreSQL unit, moves the fresh data directory
   aside, and restores the newest usable base backup of the live
   server's major version into a new data directory, replaying archived
   WAL and promoting. If any step fails, it puts the fresh directory
   back, starts the unit, and falls back to the dump.
2. **Then the newest dump.** The newest dump across the retention
   tiers is downloaded and loaded.
3. **Then blank.** With neither a usable pgBackRest backup nor a
   dump, the server starts with an empty database.

A database that already holds tables is never restored over: the
agent does nothing and starts the server against the data already
there. A B2 error while listing backups or downloading a dump — and
any pgBackRest `info` error other than "no backup" (status 1 or 2) —
stops the start instead of reporting READY, so a new server never
starts blank because B2 was unreachable. Plugins run as their own nologin service
accounts (`omni-git`, `omni-wiki`, `omni-search`), each reading its own
`/etc/omni/<plugin>-plugin.secrets` and ini directly; only the search and relay
units also load their secrets file as an `EnvironmentFile`, so the database
driver sees `PGPASSWORD`.

The server reads its secrets from `/etc/omni/secrets.env` itself (written by
`omni provision`, owned by `omni-app`, mode 0600) — no `EnvironmentFile` puts them in
its environment. That's where `JWT_SECRET`, the storage keys, and
the OAuth credentials live, kept out of the `%config` ini. The provisioner's own
Doppler token is `/etc/omni/doppler.token` (root, 0600).

## DigitalOcean infrastructure

A server needs a public IPv4 address and a DNS zone in the DigitalOcean
account behind `DO_API_TOKEN`; `omni deploy` creates the A record. The
`omni-rpms` dnf repository is open: no credentials in `omni.repo`
(`gpgcheck=1`, key at `/etc/pki/rpm-gpg/RPM-GPG-KEY-omni`), see
`packaging/REPO.md`. The strict `.ini` versus Doppler split holds everywhere:
`OAUTH_REDIRECT_BASE`, `CERTBOT_EMAIL` and `GOOGLE_OAUTH_CLIENT_ID` live in
`omni.ini`; Doppler holds secrets only (`DO_API_TOKEN`, B2 keys, the OAuth
client secret, `SERVER_SECRETS_KEY`). Replacing a server means removing the old
one and its DNS record first, then deploying the new one: `omni deploy` never
touches an existing record.

## TLS

`omni provision` issues a wildcard certificate via certbot's DNS-01 challenge
(DO DNS plugin, `DO_API_TOKEN` from Doppler, domain + email from `omni.ini`)
and hands it to the server as systemd credentials. At runtime, with
`TLS_CERT_FILE`, `TLS_KEY_FILE`, and `HTTPS_PORT` (=`443`) all set, the server
starts a second listener for external HTTPS while the plain-HTTP listener on
`PORT` stays up for internal plugin connections on the same host. Renewal runs
from `certbot-renew.timer` with a deploy hook that restarts the server.

## Observability

The server is fronted by observability middleware that times every request and
records its status.

- **`GET /metrics`** — the metrics registry, served by `obs.Metrics.Handler()`.
- **Query tracer** — the database DSN is wired with a pgx tracer so every query's
  duration lands in the observability registry. The pool doesn't dial until the
  first query, so the server starts even without a database.
- **Structured logging** — `slog` at info level to stdout (captured by the journal).

## Health endpoints

- **`GET /health/backup`** — reports backup freshness. Returns `200` when a backup
  was taken recently and `503` otherwise. This is the endpoint to alert on. See
  [Backup & recovery](backup-and-recovery.md).

- **`GET /health/live`** — the process answers. For whatever restarts a server that hangs; it
  asks the database nothing.
- **`GET /health/ready`** — 200 when the database answers, 503 when it does not. For a load
  balancer. Asked on the machine itself, `waiting_for` names the plugins that are switched on
  and approved but not connected; they do not make the server unready.

## Reading the log without a shell

`GET /logs?lines=200&contains=<text>` gives an operator (`system_admin`) the last lines of the
server's own log as `{"lines": [...]}`, oldest first. Every plugin serves the same for itself as
the handler `<name>.logs.read` with `{lines, contains}`. Both come from memory (3,000 lines, from
this start of the process on); the journal has everything.

## See also

- [Configuration](configuration.md) — every ini key and secret these units and scripts rely on.
- [Schema management](schema-management.md) — self-migrate-on-boot and the schema
  endpoints.
- [Backup & recovery](backup-and-recovery.md) — the `omni-backup` agent and restore
  drills.
