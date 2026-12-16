# Deployment

omni ships as a per-customer appliance on DigitalOcean: one droplet per
customer (no load balancer, Reserved IP per customer), golden snapshot +
automatic B2 restore for 3-9s availability. The "one self-migrating binary" bet
from [Philosophy](philosophy.md) is what makes this work — there is no migration
step to sequence, no app-vs-db version coordination. Install the RPMs, hand it
secrets, start the target, and it brings the database up to its schema and
serves. Docker is covered below — the appliance itself never uses it.

## The appliance model

One tenant per VPS. Each customer gets their own droplet, their own Postgres,
their own schema — no shared multi-tenant control plane to operate. The whole
lifecycle is three steps on DigitalOcean:

```
create-vm.sh  ──▶  snapshot.sh  ──▶  deploy.sh
(bare OS, runs    (bake a golden    (roll a per-customer droplet
 cloud-init:      image from the    from the golden image,
 open repo +      running box,      swing the reserved IP)
 omni RPMs)       scrubbed clean)
```

`cloud-init.sh` runs once on a bare box via cloud-init: OS packages, the PGDG
and TimescaleDB repos, PostgreSQL 18 + TimescaleDB + pgvector from those
repos, Doppler CLI, firewall, automatic security updates,
then installs `omni` + `omni-backup` from the open `omni-rpms` dnf repo (GPG
verified, no credentials). The GPG key and repo file are embedded in the
script itself — a bare box has no checkout to copy them from — and
`create-vm.sh` refuses to launch when the embedded copies drift from
`packaging/RPM-GPG-KEY-omni` / `packaging/omni.repo`. `omni provision` (shipped inside that RPM, run by
`omni-provision.service`) does the rest: secrets, Postgres + TimescaleDB
preload, TLS, restore-if-empty, server, plugins. `snapshot.sh` stops services,
drops the builder database, scrubs secrets, and takes a DO snapshot — the
**golden image**. `deploy.sh` rolls a per-customer droplet from that snapshot,
swings the reserved IP to it, waits for health, and deletes the old one.

Every tunable and per-customer setting belongs in `.ini` files
(`/etc/omni/*.ini`); Doppler holds secrets only (shared across droplets).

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
| Binaries | `/usr/pgsql-18/bin` | `/usr/bin` |
| Data dir | `/var/lib/pgsql/18/data` | `/var/lib/pgsql/data` |
| initdb | `/usr/pgsql-18/bin/postgresql-18-setup initdb` | `postgresql-setup --initdb` |
| systemd unit | `postgresql-18.service` | `postgresql.service` |

Repos (wired by `cloud-init.sh` on every fresh box):

- PGDG: the `pgdg-redhat-repo` RPM for the box's EL major
  (`https://download.postgresql.org/pub/repos/yum/reporpms/EL-<major>-x86_64/pgdg-redhat-repo-latest.noarch.rpm`).
- Timescale: the packagecloud `timescale/timescaledb` repo for `el/<major>`.
- On EL10, AppStream's own `postgresql18-*` packages (distro layout) are
  excluded (`appstream.excludepkgs=postgresql18*`); on EL9, the built-in
  `postgresql` module is disabled (`dnf -qy module disable postgresql`), so
  PGDG wins either way.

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
| `/etc/omni/omni.ini` | non-sensitive config (`%config noreplace`) |
| `/etc/omni/backup.ini` | backup agent config (`B2_PREFIX = backups/<domain>` per customer) |
| `/var/lib/omni` | server state — including `apps/`, where published web app versions are staged and served from ([Web apps](web-apps.md)) |

On install, the RPM `%post` creates the `omni-app` Postgres role and `omni` database
(owned by it, with the `ltree` extension and a peer-auth line in `pg_hba.conf`),
enables `omni.target`, and prints instructions for injecting secrets via a
`/etc/systemd/system/omni.service.d/secrets.conf` drop-in. First boot self-provisions:
self-migrate applies the schema, bootstrap seeds the auth tables, and plugin API keys
are issued.

## The first operator

A fresh server has no users. Name the first operator from the host after
the server has started once — install the RPM, start the server, run the
command, sign in:

```sh
sudo -u omni-app /usr/bin/omni admin grant --email you@yourdomain
```

A sign-in method (an identity provider connection) must be configured for
the operator to sign in — the command names who may become an admin, the
connection proves they are them. The same command is the way back in when
every admin has lost access. See
[Auth & identity](auth-and-identity.md#operators) for what the command does
in each case, and why an operator's account is as strong as the weakest
sign-in method enabled for that address.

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
always starts against a consistent database. Plugins run as their own nologin service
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

Each customer droplet sits behind its own **reserved IP**, so a deploy swaps
the machine without changing DNS. `deploy.sh` creates the replacement droplet
from the newest `omni-golden-*` snapshot (or `$IMAGE` when set), writes
per-customer cloud-init (`doppler.token`, `omni.ini` with
`OAUTH_REDIRECT_BASE=https://<domain>`, `backup.ini` with
`B2_PREFIX=backups/<domain>`), swings the reserved IP, waits for the server to
go active, polls health, then deletes the old droplet:

```sh
CUSTOMER=acme RESERVED_IP=x.x.x.x DOPPLER_TOKEN=dp.st... ./packaging/deploy.sh
```

Defaults: `DROPLET_NAME=omni-${CUSTOMER:-prod}`, `REGION=nyc1`,
`SIZE=s-2vcpu-4gb`, `DOMAIN=${CUSTOMER:+${CUSTOMER}.}codega.io`,
`HEALTH_URL=https://${DOMAIN}/health/backup`, and `IMAGE` resolved to the
newest `omni-golden-*` snapshot ID (`doctl compute snapshot list`).

The `omni-rpms` dnf repo is open: no credentials in `omni.repo`
(`gpgcheck=1`, key at `/etc/pki/rpm-gpg/RPM-GPG-KEY-omni`) — see
`packaging/REPO.md`. Strict `.ini` vs Doppler split holds everywhere:
`DOMAIN`/`CERTBOT_EMAIL`/`GOOGLE_OAUTH_CLIENT_ID` live in `omni.ini`, Doppler
holds secrets only (`DO_API_TOKEN`, B2 keys, OAuth secret).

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
  was taken recently and `503` otherwise. This is the endpoint `create-vm.sh` and
  `deploy.sh` poll to decide a box is live, and the one to alert on. See
  [Backup & recovery](backup-and-recovery.md).

## See also

- [Configuration](configuration.md) — every ini key and secret these units and scripts rely on.
- [Schema management](schema-management.md) — self-migrate-on-boot and the schema
  endpoints.
- [Backup & recovery](backup-and-recovery.md) — the `omni-backup` agent and restore
  drills.
