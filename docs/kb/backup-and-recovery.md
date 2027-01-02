# Backup & recovery

omni backs itself up. The backup agent ships in the same RPM as the server, runs as a
systemd service alongside it, and pushes compressed database dumps to Backblaze B2 on a
schedule — plus it restores automatically when a fresh box comes up empty. That last
part is what makes the appliance deployment safe to replace: deploy a new box for the
same domain and the agent pulls the latest dump back in before the server starts
serving.

## Strategy

- **Tool:** `omni-backup`, a Go daemon in this repo (`cmd/omni-backup`). It talks to
  the **Backblaze B2 native API** directly over HTTP for dump tiers, and to
  **pgBackRest** (over the S3 API) for the change log (WAL) and base backups.
- **Method:** logical dumps. `pg_dump -Fc --compress=zstd:3` of the whole database,
  plus pgBackRest base backups with archived WAL for point-in-time recovery.
- **Binaries:** `pg_dump`, `psql` and `pg_restore` resolve from
  `/usr/pgsql-18/bin` (PGDG PostgreSQL 18) when present, else from `$PATH`.
  A dump from an older client against the 18 server fails, so the PGDG client
  is required on the box (the `omni-backup` RPM requires `postgresql18`).
- **Store:** a B2 bucket, keyed `<prefix>/db/<tier>/<UTC timestamp>.dump`.
- **Schedule:** a GFS (grandfather-father-son) rotation across six tiers, so you keep
  fine-grained recent backups and coarse long-term ones without unbounded storage.
- **Restore:** on startup, and only when the database holds no tables of its own, the
  agent finds the newest dump across all tiers and creates the database from it
  before the server starts.

## pgBackRest: WAL archiving and base backups

Alongside the logical dump tiers, the agent runs **pgBackRest 2.60** (the
`omni-backup` RPM requires `pgbackrest`, from the PGDG repository) for
point-in-time recovery: base backups plus archived WAL to the same B2
bucket, over the S3 API.

- **Repository:** S3 in the existing bucket at `<prefix>/pgbackrest`,
  zstd compression, bundles and block incremental on. Retention keeps two
  full copies with the incrementals that depend on them and the change log
  (WAL) for them, so the last 7 days are always covered; pgBackRest
  expires the rest.
- **Config:** the agent writes pgBackRest's configuration itself at start,
  after the restore check — stanza `omni`, the existing data directory and
  socket, the existing B2 key. The file is written atomically, only when
  it changed, owner `root`, group `postgres`, mode `0640` — the key lives
  there, never on a command line or in a log. The S3 address comes from
  B2's sign-in answer (`s3ApiUrl`, API version 3 of `b2_authorize_account`),
  not from a setting; the config carries its host as the endpoint and the
  region taken from the host (`s3.<region>.backblazeb2.com`). Every
  `pgbackrest` call, and the archive command, passes `--config` with that
  file.
- **Archiving:** asynchronous, with a spool directory `postgres` owns. pgBackRest itself is run as `postgres` (it refuses to run as root), via `runuser`; the spool and log directories sit beside the data directory (`/var/lib/pgsql/18/pgbackrest-spool`, `-log`).
  PostgreSQL runs `archive_command` as `postgres`; the agent makes sure
  `archive_mode = on`, the pgBackRest archive command and
  `archive_timeout = 300`. Only `archive_mode` needs a restart: the agent
  restarts the PostgreSQL unit once (logging why first) when it was off,
  and just reloads the configuration for the other two. The order is
  config, archive settings, then the stanza (creating a stanza online
  needs archiving on): created when missing and upgraded when the
  cluster's identity changed (a box restored from a dump). A setup that
  fails is logged and retried by the background pass with the back-off,
  until it works.
- **Queue limit:** 4 GiB. With the limit, a long B2 outage drops change
  log instead of filling the disk; the next base backup starts a new
  usable range.
- **Base backups:** a full one when none exists or the newest full is 7
  days old, otherwise an incremental when the newest backup of either
  kind is 24 hours old. Each carries an annotation `timescaledb` with the
  installed extension version, which a restore needs. Success sets
  `lastBackupAt["base"]` in `state.json`; a base backup runs outside
  `backupMu`, so a schema change never waits for it.
- **WAL confirmation:** every 5 minutes the agent asks PostgreSQL to
  finish the current change log segment and checks `pg_stat_archiver`
  that it, or a later one, was archived. When it was — or when nothing
  was written since the last confirmation — `lastBackupAt["wal"]`
  becomes the time the check began. A segment not there within a minute
  leaves the time alone and is logged.
  This check runs on its own, so a dump upload or a base backup that
  takes long never makes the change log look stopped.
- **Hidden versions:** deleting through S3 only hides an object on B2,
  and hidden versions are still billed. Once a day, after an expire, the
  agent deletes for good the hidden versions under `<prefix>/pgbackrest/`
  and nowhere else, listing file versions through the B2 API with paging.
  A visible version is never deleted by this sweep. The state key
  `lastPgBackRestExpire` in `state.json` records the last expire (and so
  the last sweep); both run again 24 hours after it.
- **List calls:** B2 can cap list calls per day (they are Class C; the
  counters reset at 00:00 UTC, the account's *Caps & Alerts* page shows
  them). When the cap is used up, uploads still work but every list call is
  refused, and pgBackRest lists before it stores a change log segment — so
  the change log stops until midnight UTC. Nothing the agent does every
  minute may therefore list: `pgbackrest info` (four list calls) runs only
  when a base backup looks due, and paused dump tiers prune once an hour. A
  prune that fails is logged and does not count as a failed dump.
  A healthy day makes under 500 calls, the change log's one per segment
  included; `listcalls_test.go` holds the agent to it.
- **When B2 says the cap is used up** (`transaction_cap_exceeded`), the agent
  leaves prunes, `pgbackrest` runs and the audit archive alone for an hour and
  then asks again (`b2limit.go`). Uploads go on. PostgreSQL itself keeps trying
  to archive, so the change log comes back as soon as B2 takes it. Meanwhile
  the agent finishes no further segments: each takes 16 MB of the server's
  disk until it is stored, and pgBackRest drops the change log when more than
  4 GB wait.
- **Failure:** any pgBackRest failure is logged and retried with the
  existing back-off. It never stops the dump tiers, the audit archive or
  the path backups, and never keeps the agent from signalling READY. A
  machine without pgBackRest or without the PostgreSQL unit (development)
  runs as it does today and says so once.

The agent is `Type=notify` and ordered `Before=omni.service`: it signals `READY=1`
only after the startup restore check completes, so the server never serves against a
half-restored database.

> **Encryption.** Dumps are compressed (`zstd:3`) but **not** client-side encrypted by
> the agent — confidentiality rests on B2 bucket access controls and whatever
> server-side encryption the bucket enforces. Treat the `B2_BACKUP_*` credentials as
> the keys to the entire database and scope them to the backup bucket only.

## Retention tiers

The agent runs a one-minute ticker and, for each tier that's due, stores the
pass's single dump under that tier's own key, and prunes that tier past its
window. A due tier always stores its own copy, even when the dump is
byte-identical to another tier's: the tiers prune independently, so a tier that
borrows another's object loses it at that tier's age. Pruning never deletes
the newest object of a tier, whatever its age.

| Tier | Taken every | Kept for |
|---|---|---|
| `5min` | 5 minutes | 1 hour |
| `hourly` | 1 hour | 24 hours |
| `daily` | 1 day | 7 days |
| `weekly` | 7 days | 28 days |
| `monthly` | 1 month (30 days) | 1 year (365 days) |
| `yearly` | 1 year (365 days) | 7 years |

Where a change log is kept and has stopped for 15 minutes, the `hourly` tier
stands in for it and the `5min` tier pauses, so an outage can lose up to an
hour. Where none is kept, the `5min` tier runs.

With the `5min` tier or the change log, the worst-case data loss (recovery-point objective) is roughly
five minutes.

## Test restore and the proven rule

The agent periodically **tests** that a pgBackRest backup can actually come
back. When pgBackRest is present, a usable base backup exists for the live
server's PostgreSQL major version, and no test restore has passed in the last
30 days, the agent restores the newest usable backup (`--set=<label>`) into a
scratch directory at `/var/lib/pgsql/18/test-restore` — beside the data
directory, owned by `postgres` (mode `0700`). It is there because the state
directory, `/var/lib/omni-backup`, is `root:omni-app 0750`, which `postgres`
cannot enter, so a scratch cluster there would fail with permission denied
for every step run as `postgres`.
with archiving off, starts it on a separate port and socket directory, and
checks that recovery finished, the last replayed change-log time is within
15 minutes of the last WAL confirmation, and every table in `public` of the
live database is present. A failed test restore is retried only once its
failure is at least 24 hours old. The scratch server is always stopped and
the directory removed; the live cluster is never touched. With no pgBackRest
or no usable base backup, nothing is recorded.

The **proven rule** is the safety net for the frequent dump tiers. Backups
are *proven* only when a test restore passed within 35 days **and** the
change log was confirmed within 15 minutes. While proven, the `5min` and
`hourly` dump tiers pause — they still prune once an hour (keeping their newest
object), but take no new dumps — because pgBackRest's base backups and archived WAL
already cover those intervals. When the test restore lapses, both resume; when the
change log stops, only `hourly` does. Daily, weekly, monthly, yearly and pre-migration dumps are
unaffected. Anything missing or unparseable counts as not proven.

## Pre-migration backups

Schema migrations take their own backup first. The agent listens on a
localhost-only unix socket (`BACKUP_SOCK` in `backup.ini`, default
`/run/omni-backup/omni-backup.sock`, mode `0770` so the migrator's group can
reach it) with two routes:

The socket lives inside `/run/omni-backup/` (created from boot by tmpfiles)
rather than as a single file: the directory exists from boot, survives agent
restarts without a stale file bind-mount, and lets `omni.service` allow the
directory instead of racing the bind.

- `POST /backup` — takes a full `pg_dump -Fc` immediately and records
  it as the covering backup: `{key, hash, at, uploaded}`. When the
  dump is byte-identical to the last recorded pre-migration backup
  nothing is re-uploaded and the existing key is returned — identical
  content needs no duplicate bytes, and the response still names the
  exact artifact covering the migration. A request whose caller hung up
  while it waited for a running backup takes none.
- `GET /health` — daemon state (`lastBackupAt`, `preMigration`) for
  diagnostics. (The server's `GET /health/backup` remains the
  monitoring signal.)

Artifacts live under `<prefix>/db/pre-migration/<UTC timestamp>.dump`
— out of the GFS tiers' way — kept 30 days and pruned on each
triggered backup. Undated objects are never pruned. The state records
`preMigration: {key, hash, at}`, and every backup-authorized apply
(see [Schema management](schema-management.md)) writes that key
alongside the schema version, so each applied schema names the
restore point that undoes it.

The daemon also records `lastBackupKey` / `lastBackupHash` per tier
on every upload. That pair is what lets a migration *cite* an
already-fresh tier backup instead of taking a new dump: anything
with a known key newer than the RPO needs no new bytes. State files
from before this tracking carry times but no keys; readers treat a
keyless backup as "unknown" and fall through to a triggered dump
rather than citing blind — the first post-upgrade backup mints keys
and the fast path engages from then on. A tier with a time but no key
is due immediately on the next pass, so a tier whose upload was once
skipped as identical to another tier's gets its own stored copy.

Concurrency is a mutex shared with the ticker loop: a trigger
arriving mid-tier-backup waits, and vice versa. State writes are
tmp-file + rename, so a crash can never leave a half-written
`state.json` behind. Every dump this daemon takes is a full `pg_dump`; pgBackRest base
backups are full or incremental, and the change log (WAL) is archived
continuously, so point-in-time recovery is available. The pre-migration
guarantee is structural: the only question is *which* full backup covers
a given migration, and the recorded key answers it.

## Configuration

The agent is configured by `/etc/omni/backup.ini` (non-secret config, ships
with the RPM) plus a secrets file (`/etc/omni/backup.env`, root-owned `0600`; `.env` in
development) for the two B2 secrets, which the agent reads itself — never from
its environment. See [Configuration](configuration.md) for the full table.

| Name | Meaning | Default |
|---|---|---|
| `B2_BACKUP_KEY_ID` | B2 key ID | **required** |
| `B2_BACKUP_APPLICATION_KEY` | B2 application key | **required** |
| `B2_BACKUP_BUCKET` | B2 bucket (config in `backup.ini`; `omni deploy` sets it from the backup key) | `codega-backup` (a checkout) |
| `B2_PREFIX` (`B2_BACKUP_PREFIX` legacy) | key prefix within the bucket | `backups` (per-customer droplets use `backups/<domain>`) |
| `PGHOST` / `PGUSER` / `PGDATABASE` | dump target | `/var/run/postgresql` / `postgres` / `omni` |
| `PATHS_DIR` | directory of `*.conf` path-lists to back up alongside the DB | `/etc/omni-backup/paths.d` |
| `STATE_FILE` | local backup/restore state (`0644`, `0750 root:omni-app` parent so `omni.service` can read it) | `/var/lib/omni-backup/state.json` |
| `PGBACKREST_CONFIG` | pgBackRest config file the agent writes (root:postgres, 0640) | `/etc/pgbackrest/pgbackrest.conf` |
| `PGDATA` | PostgreSQL data directory pgBackRest backs up | `/var/lib/pgsql/18/data` |
| `PG_UNIT` | systemd unit name for the PostgreSQL server | `postgresql-18.service` |

Per-customer isolation: every droplet scopes `B2_PREFIX = backups/<domain>`
(`omni deploy` sets it; `omni provision` rewrites an unscoped `backups` via
`ensureBackupIni`), so DB dumps, pre-migration dumps, audit archives, and
backed-up paths never collide in `codega-backup`. The backup socket is
`root:omni-app` `0660` so `omni.service` can dial it; the agent runs one tick
immediately after `READY=1`.

## Backing up files alongside the database

Some on-disk state isn't in Postgres — SSH deploy keys, plugin configs. The agent
also backs up arbitrary file paths. Drop a `*.conf` file in `PATHS_DIR` listing one
absolute path per line; the agent uploads each whose mtime changed to
`<prefix>/paths/<path>`, and restores them on startup. For example:

```sh
echo /etc/omni-git/id_ed25519 > /etc/omni-backup/paths.d/git-keys.conf
```

is how an SSH deploy key survives a droplet replacement.

## Monitoring

The agent persists its progress to `state.json` (`STATE_FILE`, default
`/var/lib/omni-backup/state.json`), recording `lastBackupAt` per GFS tier — the
authoritative record of when each tier last succeeded. The server reads that same
file (the two processes share it on disk), so monitoring reflects the dumps actually
being taken.

**`GET /health/backup`** reads `state.json` and reports whether backups are
fresh. When the state records a `wal` time (the change log is in B2 up to this
time), freshness is `wal` within **15 minutes** — a
fresh dump of any tier does not hide a change log that has stopped. When the state
records a `base` time (the newest full or incremental copy), backups are also
stale once `base` is over **48 hours** old. A state with neither keeps the
original rule: the newest time of any tier within 15 minutes. `200` when
fresh, `503` when stale, never run, or the state is unreadable. A `503`
carries `reason`, a short plain sentence naming what is stale; a healthy
response has no `reason`. A failed test restore is reported as
`restoreCheckError` when set, but does not make backups stale, since dumps
continue. It's the signal to alert on; a `503`, or a climbing `ageSeconds`, means backups have stalled.

```json
{ "healthy": true, "lastBackupAt": "2026-06-20T14:00:31Z",
  "lastBackupTier": "5min", "ageSeconds": 22 }
```

**Stale-backup alerts.** The server itself watches the same file. Once a minute
(first check five minutes after start, so a fresh box can take its first backup)
it decides fresh or stale with the same rule as `/health/backup`. When backups go stale, every enabled human `system_admin` of the root group
gets a `Backups have stopped` notification (one row per recipient, shared
`broadcast_id`, `source` = `system`, `resource_type` = `backups`) — once per
outage: dismissing it or restarting the server does not bring it back. The
notice body uses the same `reason` as the health route, so a stopped change
log reads differently from a missing base backup, and says that a full copy is
taken every hour meanwhile. Those copies are no recovery: one outage is one
notice, and `Backups are running again` comes when the change log itself has
caught up. When backups are fresh again, the open error copies are dismissed and the admins get
`Backups are running again`. A machine with no state file at all (no backup
agent, e.g. development) stays silent.

**Back-off after failure.** If a tier's dump fails, the scheduled pass stops
there — no further tier dumps that pass — and the next scheduled attempt waits
1 minute, then 2, 4, 8, and at most 15 minutes. A tier that succeeds resets
the wait. The wait is in memory only; the on-demand backup over the socket is
unaffected, and the audit archive and path backups of a pass run as before.

## Recovery

### Replacing a box (the normal case)

This is automatic and is the whole point of the design. Deploy a fresh box for
the same domain (`omni deploy <domain>` scopes `backup.ini` to
`backups/<domain>`); the agent authorizes against B2,
finds the newest dump under `backups/<domain>/db/`, and, since the new box's
database is empty, restores it before signalling the server to start. It loads the dump into
`omni_restore`, gives every object to `omni-app`, and renames it to `omni` only when all of
that worked. A restart of a box in use never restores.

A dump loads only under the TimescaleDB version it was taken with. When the new box has a
newer one, the agent downloads the older package, uses its files for the load, and then
updates the extension. When the box has an *older* one it stops with a message: update the
TimescaleDB package and start `omni-backup` again.

`omni deploy` never
changes an existing DNS record, so delete the old box's A record (or point it
at the new box) before deploying; the old box must be gone first, since two
boxes on one backup folder overwrite each other.

### Restoring to a point in time

Logical dumps restore to the moment each was *taken*, not to an arbitrary instant —
the granularity is the tier interval (down to ~5 minutes for recent data). For an
arbitrary instant, pgBackRest restores the newest base backup and replays archived
WAL to a target time.

#### Into a scratch directory (a few rows out)

Run everything as `postgres` (pgBackRest, `pg_ctl` and `psql` refuse root):

```sh
runuser -u postgres -- mkdir -p /var/lib/pgsql/18/test-restore
runuser -u postgres -- pgbackrest --config=/etc/pgbackrest/pgbackrest.conf \
  --stanza=omni --pg1-path=/var/lib/pgsql/18/test-restore \
  --type=time --target='2026-12-28 10:00:00' --target-action=promote \
  --archive-mode=off restore
```

Place the TimescaleDB files the backup was taken with (the agent's
`placeTimescale`, or download the matching `timescaledb-2-postgresql-18`
package and install its `.so`/`.sql` files beside the installed ones),
then start the scratch server on its own port and socket directory, with
archiving off:

```sh
runuser -u postgres -- /usr/pgsql-18/bin/pg_ctl -D /var/lib/pgsql/18/test-restore \
  -o "-p 55432 -k /var/lib/pgsql/18/test-restore -c listen_addresses='' -c archive_mode=off" \
  -l /var/lib/pgsql/18/test-restore/log start
```

Copy rows out, then stop and remove the scratch directory:

```sh
runuser -u postgres -- /usr/pgsql-18/bin/pg_dump -h /var/lib/pgsql/18/test-restore -p 55432 \
  -U postgres -t public.<table> omni
# or: runuser -u postgres -- psql -h /var/lib/pgsql/18/test-restore -p 55432 -U postgres -d omni \
#       -c "COPY public.<table> TO STDOUT"
runuser -u postgres -- /usr/pgsql-18/bin/pg_ctl -D /var/lib/pgsql/18/test-restore stop
```

Do **not** overwrite the live database to recover a single row.

#### Over the live database

Stop the unit, move the data directory aside, restore with
`--type=time --target-action=promote` into the data directory, then start
and update the extension:

```sh
systemctl stop postgresql-18
mv /var/lib/pgsql/18/data /var/lib/pgsql/18/data.bak
runuser -u postgres -- pgbackrest --config=/etc/pgbackrest/pgbackrest.conf \
  --stanza=omni --pg1-path=/var/lib/pgsql/18/data \
  --type=time --target='2026-12-28 10:00:00' --target-action=promote restore
systemctl start postgresql-18
runuser -u postgres -- /usr/pgsql-18/bin/psql -U postgres -d omni \
  -c 'ALTER EXTENSION timescaledb UPDATE'
```

For how a new server restores itself, see [Deployment](deployment.md).

### Verifying restorability

The strongest guarantee that backups are good is that the deploy path restores from
them on every box replacement: the agent's startup restore (`Type=notify`, before
`omni.service`) re-creates the database from the newest dump and only signals `READY=1`
if that succeeds — so a corrupt or unreadable dump fails the deploy loudly, before the
server ever serves. The periodic test restore (above) proves the pgBackRest path the
same way, without a deploy. Treat a failed `omni-backup` unit, a `503` from `/health/backup`
(which now reflects real dump freshness), or a deploy that won't come up as an
incident.

---

> **Note — legacy WAL-G toolchain.** An earlier, alternate backup approach using
> WAL-G + WAL archiving + PITR lives in `scripts/backup.sh`, `restore.sh`, and
> `verify-recovery.sh` (and the older `docs/backup-recovery.md`). It targets the old
> `codegen` database and `/etc/codegen/wal-g.env`, and is **not** wired into the
> current systemd/RPM deployment. The production system is the `omni-backup` agent
> described above. Prefer it; the WAL-G scripts are kept for reference only.

## See also

- [Deployment](deployment.md) — the systemd units and the deploy flow.
- [Configuration](configuration.md) — the `B2_BACKUP_*` and `PG*` knobs.
