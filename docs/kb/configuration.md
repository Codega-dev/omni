# Configuration

## The config/secret split (normative, enforced)

Three homes, no exceptions:

1. **Non-secret config → RPM `.ini` files** (`/etc/omni/*.ini`, dev layers
   under `configs/`). The ini file is AUTHORITATIVE: code reads it directly
   (never via the environment) through a `Config` struct with hardcoded dev
   defaults. A value in the environment is ignored, whatever its name.
   Reference implementations: `plugins/relay/`, and for the server
   `cmd/omni/serverconfig.go` over `internal/serverini`.
2. **Secrets → the secrets file only.** In production Doppler is the source:
   `omni provision` reads its bootstrap token from `/etc/omni/doppler.token`
   (root, 0600) and renders the fetched values into the server's
   `/etc/omni/secrets.env` (0600, owned by the service user) and each
   plugin's `/etc/omni/<plugin>-plugin.secrets`. In development the root
   `.env` (gitignored) is the server's secrets file, and a plugin's is
   `configs/<plugin>-plugin.secrets` beside its dev ini (gitignored). Each
   program reads its own file, once — the server into a `Secrets` struct
   (`cmd/omni/secrets.go`), a plugin through `plugin.ReadSecrets` into its
   `Config` — and passes each consumer the field it needs: secrets are never
   read from, or written to, the process environment. The complete inventory
   is `packaging/doppler-inventory.md` (names only, never values). Adding a
   secret means adding one row there plus one `writeEnvFile` or
   `writeEnvFileOptional` entry in `cmd/omni/provision.go`.
3. **Plugin identity → bootstrap** (peer-checked socket in production,
   loopback in development), never a stored API key
   (`plugin.Connect`). The endpoint is the plugin's `OMNI_ENDPOINT` ini
   key (or `--endpoint`); the CA file and state directory are the
   `--ca-file` and `--state-dir` flags (the state directory defaults to
   `platform.StateDirectory()`); the one-time enrol token is
   `OMNI_ENROLL_TOKEN` in the plugin's secrets file. None come from the
   environment.

**The rule: configuration from the ini, secrets from the secrets file, OS
facts from `platform`, nothing else.** Only the `platform` package reads the
process environment; `os.Getenv`, `os.LookupEnv`, `os.Environ` or
`syscall.Getenv` anywhere else in omni (including `plugins/` and `plugin/`) is
a violation. Building a child process's environment (`cmd.Env = …`) is not a
read; code that filters or edits the inherited environment before handing it
to a child starts from `platform.Environ()`. There is no allowlist and no environment-writing loader
(`iniconfig.Load`/`ParseFile` and their `inischema`/`plugin` re-exports are
gone).

Enforcement: mci's sweep runs rule **`envconfig`**
(`mci/cmd/mci/envconfig.go`) over this checkout every pass and files a bug per
violation — an environment read outside `platform`, or a secret value in a
shipped `.ini` — as `source: conformance` with `data.rule = envconfig`. mci's
`TestEnvConfigTreesAreClean` fails on any finding before review. To add a tunable: ini entry (with schema directives) + `Config`
field + guard test proving env doesn't move it - the `declareConfig`
schema entry derives from the ini via `inischema.ParseIniSchema`, no
hand-written field list (re-exported as `plugin.ParseIniSchema` for
existing plugins). To add a secret: Doppler name + secrets-file mapping +
`ConfigSecret` declaration, read through the server's `Secrets` struct or a
plugin's `plugin.ReadSecrets`, never the ini and never `os.Getenv`.

What follows is the reference for every knob. Each name below is an ini key
unless the table marks it a secret; a secret is read from the secrets file,
never from the environment.

Operator-tunable settings — and in particular everything a plugin owns —
do **not** live in env vars. A plugin declares its settings with
`DeclareConfig`; the garnish plugins page renders them as a form; accepted
sets persist to the plugin's ini file and apply on restart. Plugins read
no environment at all (secrets come from their secrets file): never add a
new env var for something an operator should tune — declare it as plugin config
so it is editable, validated, and persisted from the plugins page. See
[Plugins](plugins.md).

## Where values come from

**Configuration** comes from the omni.ini layers (`internal/serverini`), merged
with the earliest file winning per key:

1. `/etc/omni/omni.ini` — production, written by `omni provision`. When it
   exists it is the **only** layer.
2. `configs/omni.local.ini` in the working directory — gitignored. For a
   `dev --all` project server this is the project's own `PORT` and
   `DATABASE_URL`, written by `omni project-server init`.
3. `configs/omni.local.ini` in the omni checkout — gitignored, one developer's
   values.
4. `configs/omni.dev.ini` — committed, sparse: only keys whose shipped value is
   wrong for every developer. A blank value selects the code default.
5. `configs/omni.ini` — the shipped file and the schema source.

Hardcoded dev defaults fill whatever no layer sets. Each line is `KEY = value`
(one layer of surrounding quotes is stripped); `;` and `#` start comments.
`omni dev` passes the few per-child decisions it makes (port, absolute schema
dir, checkout, project name, supervision, extra plugins) on the child's command
line as `--dev-*` flags — never through its environment. A supervised plugin
gets `--repo-dir` (the omni checkout, which anchors its shipped ini and dev
secrets file), `--project` under `dev --all`, and `--endpoint` (its server).

**Secrets** come from the secrets file only: the first that exists of
`/etc/omni/secrets.env` (production; written by `omni provision`, mode 0600,
owned by the service user, which reads it directly — the server warns when it
is group/world readable) and `.env` in the working directory (development).
The mode check is skipped on a Windows drive mounted into WSL without the
`metadata` option (9p, `aname=drvfs`), where every file reads 0777 and no mode
can be stored.
`loadSecrets` parses it with `iniconfig.Pairs`, which touches no environment
variable. The server's own secrets are `JWT_SECRET`,
`GOOGLE_OAUTH_CLIENT_SECRET`, `SERVER_SECRETS_KEY` and
`PGPASSWORD` for a passworded database role (applied to the server's pools when
the DSN omits the password, so a DSN in an ini never carries one); every other
pair in the file is a storage-backend credential — including a leftover
entry for the removed operator credential, which is tolerated, never read,
and warned about once at start (see the upgrade note in
[Auth & identity](auth-and-identity.md); the environment is not checked for
it). The DB-managed secret
(`JWT_SECRET` in the `server_secrets` table) merges into
the same struct when the file leaves it empty; a value in the file wins.

**Nothing is read from the environment.** A secret or configuration key set
there (a stale shell export, a unit `EnvironmentFile`) does nothing, and the
server does not look: delete it.

`omni project-server init` follows the same rule: the file-storage secrets it
propagates into a project's `.env`, and the admin DSN `OMNI_PGADMIN_URL` it
defaults `--admin-url` to, come from the omni checkout's `.env` (the dev
secrets file), never from the caller's shell.

At startup the server derives a schema from the shipped ini file
(`inischema.ParseIniSchema`) and checks the merged pairs against it
(`inischema.CheckPairs`): unknown keys (typos the loader would silently
ignore) and values that do not parse as their declared type log warnings,
never errors - a bad key surfaces instead of bricking a restart.

## Plugin configuration

Each plugin owns its settings: it declares a schema (`DeclareConfig`), the
plugins page renders the schema as a form with the redacted current values,
and accepted sets persist to the plugin's ini file
(`/etc/omni/<name>.ini`, dev fallback `configs/<name>.ini`) and apply on
restart — the page offers Kill after saving when a restart is required. The
server only caches the schema and values; the plugin stays the authority.

New plugins derive the schema from the ini file instead of hand-writing
it (`inischema.ParseIniSchema` over the shipped ini, plus `WithSecret` for
secrets-file fields): the comment above each key becomes the form hint, the
value infers the editor type, and `label:` / `type:` / `options:` /
`required:` / `restart:` / `format:` directives declare the rest.
Directives are lowercase-only (a capitalised prose opener like `Options:`
stays doc). `format: csv` renders a string as an inline item list on the
Configure tab while the wire value stays a comma-joined string.
In dev, GUI saves land in the gitignored `configs/<name>.local.ini`
overlay (`inischema.ResolveIniFiles`), never the checked-in file — one
developer's edits never move another's. Reference implementations:
`plugins/wiki/` (no secrets), `plugins/comms/` (four secrets, read from
`/etc/omni/comms-plugin.secrets`).

Dev versus prod values ride file layers. The shipped `configs/<name>.ini`
carries the values that work in prod (the RPM installs it as
`/etc/omni/<name>.ini`, `%config(noreplace)`); the code carries the
defaults that work in dev. Between them sits the committed
`configs/<name>.dev.ini`: sparse, naming only keys where the shipped
value is wrong for dev. A BLANK value there means "use the code default"
and wins over the shipped file; an absent key falls through to it. The
read order is `/etc` alone when installed, else overlay, dev file, base;
the schema always derives from the complete shipped file, never a
partial layer. Dev files never carry secrets.

The rule that keeps this honest: **no new env vars for tunable settings.**
Paths, intervals, feature flags, model names, source lists — anything an
operator would change after install — must be declared plugin config, so it
is validated, editable from the plugins page, and persisted without shell
access. Secrets live in the secrets file (API keys, tokens, bind passwords),
not in env vars — the one carve-out is the database driver's own
`PGPASSWORD`, which pgx reads itself; ports, listen addresses, DSNs and file locations are ini
keys like everything else. A tunable that only exists as an env var is a
review failure: it is uneditable from the UI, invisible to validation, and
lost on the next rebuild of the environment.

### Wiki brand folder

The wiki plugin reads the brand of printed documents from an optional folder,
set by its config key `WIKI_BRAND_DIR` (in `/etc/omni/wiki-plugin.ini` or the
plugins page). Unset means no brand. A folder fault is logged once with its
reason and the plugin keeps running with no brand.

The folder holds a `brand.json` file and up to two PNG pictures it names.
Every key of `brand.json` is optional, and an unknown key is an error:

| Key | Meaning |
|---|---|
| `name` | The short name of the organisation. |
| `legal_name` | The full name in the legal line, e.g. `Harbour Ferry Company Ltd`. |
| `website` | The website, printed as written. |
| `confidential` | An object from language code to text. The notice of the requested language is used, else `en`, else nothing. |
| `logo` | File name in the folder of the PNG at the head of the cover. |
| `mark` | File name in the folder of the PNG beside the title in the running header. |
| `colors` | An object with `cover` and `accent`, each a `#rrggbb` colour. |

Picture names must stay inside the folder (no absolute path and no `..`
component), and each picture is a PNG of at most 2 MiB and 4000 pixels a side.

Invented example for a harbour ferry service:

```ini
WIKI_BRAND_DIR = /etc/omni/wiki-brand
```

`/etc/omni/wiki-brand/brand.json`:

```json
{
  "name": "Harbour Ferry",
  "legal_name": "Harbour Ferry Company Ltd",
  "website": "https://harbour-ferry.example",
  "confidential": {
    "en": "Internal — Harbour Ferry only",
    "de": "Intern — nur für den Fährdienst"
  },
  "logo": "logo.png",
  "mark": "mark.png",
  "colors": {
    "cover": "#0b3d5c",
    "accent": "#e08a1e"
  }
}
```

## Core server

| Name | Meaning | Default |
|---|---|---|
| `OMNI_SCHEMA_DIR` | Directory the engine seeds the IR from at startup. Once `schema_versions` is populated, the DB is authoritative and this is only the first-boot seed path. | **required** (fatal if unset) |
| `OMNI_WEBAPP_DIR` | Static directory served at `/` until a published web app version goes live; see [Web apps](web-apps.md). | unset |
| `OMNI_APPS_DIR` | Where published web app versions are staged and served from. Empty disables publishing — `POST /apps/publish` answers `503`; see [Web apps](web-apps.md). | `/var/lib/omni/apps` (production ini); empty in dev |
| `OMNI_APPS_DOMAIN` | The domain that gives each group's published app its own host, `<group handle>.<domain>`; the app origin is that host with the scheme and port of `OAUTH_REDIRECT_BASE`. Empty (the default) turns group apps off; see [Web apps](web-apps.md). | unset |
| `DATABASE_URL` | Postgres DSN for the runtime (DML) pool. Never carries a password in the ini; a passworded role takes it from the `PGPASSWORD` secret. | `postgres://postgres:postgres@localhost:5432/omni?sslmode=disable` (stock local Postgres) |
| `PORT` | Plain-HTTP listen port. | `8080` |
| `BIND_ADDR` | Address the plain-HTTP listener binds: loopback in production, all interfaces in dev (`configs/omni.dev.ini`). | `127.0.0.1` |
| `MIGRATE_DATABASE_URL` | Optional DSN for a separate DDL/migration role. | falls back to the `DATABASE_URL` pool |
| `PLUGIN_TRUST` | Which plugin rows are approved at install: `packaged` (default) trusts a roster drop-in or baseline seed row when it is created, and marks it `Plugins.packaged` — a row an earlier registration left pending is promoted when its drop-in lands — while `manual` leaves every row pending for an administrator. Official plugins shipped from their own repo (mci) install a drop-in like the rest. Registration-only rows (no drop-in: a remote third-party plugin) are never approved by policy under either value. One-directional: `manual → packaged` approves pending packaged rows on the next boot, `packaged → manual` approves nothing new and un-approves nothing. | `packaged` |
| `OMNI_DEV_SIBLING_PLUGINS` | Dev only (`omni dev`): official plugins whose source lives in its own checkout beside omni's, comma-separated, relative to the omni checkout; each existing one is discovered like a `plugins/` directory (base name = plugin name) and trusted through `trustOnInstall` under `PLUGIN_TRUST`. Never read by the production server. | `../mci` |
| `MCP_RESULT_LIMIT` | Bytes at which one [MCP](mcp.md) tool result is cut and suffixed with a note naming `limit`/`offset` pagination (the `mcp_result_limit` setting). | `262144` |
| `QUERY_REPLY_LIMIT` | Number of bytes above which a `/query` reply is refused with one GraphQL error coded `REPLY_TOO_LARGE` instead of being sent; see [Queries & filtering](queries-and-filtering.md#pagination). A value that does not parse or is not positive keeps the default. | `8388608` |

## Schema management

See [Schema management](schema-management.md) for what these gate.

| Name | Meaning | Default |
|---|---|---|
| `SCHEMA_ENDPOINTS` | Set to `off` to disable the `/schema/*` operator routes (which otherwise mount behind the operator gate — a signed-in `system_admin`). | enabled |
| `SCHEMA_AUTO_MIGRATE` | Set to `off` to skip the self-migrate-on-boot step (for deployments that bake schema at provision time). | enabled |
| `PLUGIN_PERMISSIONS` | Plugin-denial handling: `enforce` denies an ungranted plugin call, `record` logs and audits it as `permission.observed` and lets it proceed. Record mode exists for the mci checker's dynamic pass and for migrating a deployment; it is never the default. | `enforce` |

## Auth and identity

| Name | Meaning | Default |
|---|---|---|
| `JWT_SECRET` | Signing key for SSO login JWTs. **Not required** — if unset, an ephemeral random key is generated per process, so all sessions reset on every restart. Set it in production. | ephemeral random |

See [Auth & identity](auth-and-identity.md).

## OIDC / SSO

The browser SSO routes mount whenever `OAUTH_REDIRECT_BASE` is set — even
with no legacy provider, so plugin-only connections work. `GET
/auth/connections` lists the login connections (plugin-owned when the
auth plugin is connected, else the legacy providers below).

| Name | Meaning | Default |
|---|---|---|
| `GOOGLE_OAUTH_CLIENT_ID` | Google OIDC client ID (public; ini). **Deprecated** — move the connection into the auth plugin (see [the cutover runbook](plugins/auth/auth.md)); the plugin wins on name collision. | unset |
| `GOOGLE_OAUTH_CLIENT_SECRET` | Google OIDC client secret (**secret**, secrets file). | unset |
| `OAUTH_REDIRECT_BASE` | The server's public origin; the provider redirect URI is `<base>/auth/<provider>/callback` and must be registered with the provider. Required for any browser flow to start. | unset |
| `OAUTH_ALLOWED_REDIRECTS` | Comma-separated allowlist of non-loopback post-login redirect targets: origins, each optionally with a path. A target must match an entry's scheme and host exactly and sit at or below its path. Loopback is always allowed for native desktop clients. | unset (loopback only) |

Who may *auto-create* an account on first sign-in is configured in the database
(`SignupRules`), not here — seed with `omni signup-rule add ...`.

The auth plugin's connections live in its own ini file
(`configs/auth-plugin.ini`): `AUTH_OIDC_PROVIDERS` is a JSON array with
one object per upstream IdP. Each entry takes `name`, `issuer_url`,
`client_id` (required) plus `link_by_email` (claim an existing account
by email on first sign-in; default off), `scopes` (default
`["openid","email","profile"]`; an explicitly empty list is a
configuration fault), `email_claim` (default `"email"`),
`email_verified` (`"claim"` — the token's `email_verified` must be true —
or `"trusted"` for providers with no such claim, Vault being the known
case; default `"claim"`), `subject_claim` (default `"sub"`; `"oid"` for
Entra), and `display_name` (login-button label; default the name).
Per-provider secrets (`AUTH_OIDC_<NAME>_SECRET`) arrive via
`/etc/omni/auth-plugin.secrets`, never the ini and never the environment.

## TLS

When all three are set, a second listener serves external HTTPS while the plain-HTTP
listener on `PORT` stays up for internal plugin connections (same host, no cert).

| Name | Meaning | Default |
|---|---|---|
| `TLS_CERT_FILE` | Path to the certificate chain (e.g. certbot `fullchain.pem`). | unset |
| `TLS_KEY_FILE` | Path to the private key (`privkey.pem`). | unset |
| `HTTPS_PORT` | HTTPS listen port (e.g. `443`). | unset |

## Storage adapter credentials

Storage backends are pluggable (see [Files & storage](files-and-storage.md)).
Credentials come from the secrets file (`.env` in development) **only for the
adapters your schema actually uses** — an unconfigured adapter reads nothing, and
an environment variable of the same name is ignored. Each adapter is handed its
credentials as a constructor argument. Required means the adapter's factory
errors if the key is missing from the secrets file.

| Adapter | Names | Notes |
|---|---|---|
| Backblaze B2 | `B2_KEY_ID`, `B2_APP_KEY` | both required |
| S3 | `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` | both required; the *names* are themselves overridable via the adapter's `key_id_env` / `secret_key_env` config keys, which name keys in the secrets file (these are the defaults). Bucket/region/endpoint come from adapter config. |
| Cloudinary | `CLOUDINARY_API_KEY`, `CLOUDINARY_API_SECRET` | both required |
| Dropbox | `DROPBOX_APP_KEY`, `DROPBOX_APP_SECRET` | optional |
| OneDrive | `ONEDRIVE_CLIENT_ID`, `ONEDRIVE_CLIENT_SECRET`, `ONEDRIVE_TENANT_ID` | all three required to enable |
| Google Drive | `GOOGLE_SERVICE_ACCOUNT_JSON` (inline JSON) **or** `GOOGLE_SERVICE_ACCOUNT_FILE` (path) | either enables it |
| Local (dev) | `LOCALAPPDATA` | Windows only; picks the dev storage root |

## Plugin identity

Plugins hold no stored API key: a plugin on the server's host gets an
ephemeral key from the bootstrap endpoint at startup (rule 3 above), and
reads its endpoint (`OMNI_ENDPOINT`) from its own ini. A plugin on another
host is enrolled with a one-time token instead: `omni enroll-token --name
<x>` mints it on the box, the plugin redeems it from `OMNI_ENROLL_TOKEN`
in its secrets file (`/etc/omni/<plugin>-plugin.secrets`) at startup
(`plugin.Connect`), the issued key persists in
`<state dir>/omni-credentials.json` and is renewed down the registration
socket. The state directory is `--state-dir`, else
`platform.StateDirectory()` (the first `$STATE_DIRECTORY` entry systemd
sets). `--ca-file` adds the appliance's CA to the plugin's trust roots and
`--endpoint` overrides the ini's `OMNI_ENDPOINT`. A plugin reads none of
these from the environment, and `plugins/chat` is the example that follows
the same path. See [Plugins](plugins.md).

## Backup agent

The `omni-backup` daemon is a separate binary with its own ini
(`/etc/omni/backup.ini`) plus a secrets file
(`/etc/omni/backup.env`, mode 0600, else `.env`) for the two B2 secrets; the
daemon reads it directly and no `EnvironmentFile` loads it. See [Backup & recovery](backup-and-recovery.md).
The daemon resolves the `pg_dump` / `psql` / `pg_restore` client binaries from
`/usr/pgsql-18/bin` (PGDG PostgreSQL 18) when present, else from `$PATH`.

| Name | Meaning | Default |
|---|---|---|
| `B2_BACKUP_KEY_ID` | B2 key ID for the backup bucket. | **required** |
| `B2_BACKUP_APPLICATION_KEY` | B2 application key. | **required** |
| `B2_BACKUP_BUCKET` | B2 bucket name (config in `backup.ini`; `omni deploy` sets it to the bucket of the backup key). | `codega-backup` (a checkout) |
| `B2_BACKUP_PREFIX` | Key prefix within the bucket. | `backups` |
| `PGHOST` | Postgres host/socket for `pg_dump`/`pg_restore`. | `/var/run/postgresql` |
| `PGUSER` | Postgres role. | `omni-app` |
| `PGDATABASE` | Database to dump. | `omni` |
| `PATHS_DIR` | Directory of `*.conf` path-lists to back up alongside the DB. | `/etc/omni-backup/paths.d` |
| `STATE_FILE` | Local backup/restore state. | `/var/lib/omni-backup/state.json` |
| `BACKUP_SOCK` | Unix socket for on-demand pre-migration backups (`POST /backup`). Mode `0770`; the migrator's user needs group access. Must match the server's `OMNI_BACKUP_SOCK`. | `/var/run/omni-backup.sock` |
| `PGBACKREST_CONFIG` | pgBackRest config file the agent writes (root:postgres, 0640, key inside). | `/etc/pgbackrest/pgbackrest.conf` |
| `PGDATA` | PostgreSQL data directory pgBackRest backs up. | `/var/lib/pgsql/18/data` |
| `PG_UNIT` | systemd unit name for the PostgreSQL server. | `postgresql-18.service` |

## Migrator backup policy

`migrate apply` and `POST /schema/apply` take a covering backup first unless
`--allow-destructive` / `allowDestructive:true` is passed. See
[Schema management](schema-management.md) and
[Backup & recovery](backup-and-recovery.md#pre-migration-backups).

| Name | Meaning | Default |
|---|---|---|
| `OMNI_BACKUP_SOCK` | Where to reach the backup daemon. Absent socket keeps today's refusal behavior (dev). | `/var/run/omni-backup.sock` |
| `OMNI_BACKUP_STATE` | State file read only to describe failures (`never configured` vs `last backup X ago`). | `/var/lib/omni-backup/state.json` |
| `OMNI_BACKUP_MAX_AGE` | Accepted recovery-point objective: a backup with a known key newer than this is cited with no new dump; older or absent triggers one. | `15m` |
| `OMNI_BACKUP_TIMEOUT` | Bounds the pre-migration dump+upload (runs before DDL, never inside it). | `10m` |

## A minimal production omni.ini

```ini
PORT = 8080
DATABASE_URL = postgres:///omni?host=/var/run/postgresql&user=omni-app
OMNI_SCHEMA_DIR = /usr/share/omni/schema
OMNI_WEBAPP_DIR = /usr/share/omni/webapp
OMNI_APPS_DIR = /var/lib/omni/apps
B2_BUCKET = my-files-bucket
B2_REGION = us-west-004
OAUTH_REDIRECT_BASE = https://codega.io
OAUTH_ALLOWED_REDIRECTS = https://codega.io/, https://app.codega.io/
TLS_CERT_FILE = /run/credentials/omni.service/tls-cert
TLS_KEY_FILE  = /run/credentials/omni.service/tls-key
HTTPS_PORT    = 443
CERTBOT_EMAIL = admin@codega.io
```

The TLS paths are systemd credentials. `omni provision` writes an
`omni.service.d/tls.conf` drop-in whose `LoadCredential=` lines load the certbot
certificate and key, so `/etc/letsencrypt` stays readable by root alone, and a
certbot deploy hook restarts the server after each renewal.

Strict `.ini` vs Doppler split: `DOMAIN` (as `OAUTH_REDIRECT_BASE`),
`CERTBOT_EMAIL`, and `GOOGLE_OAUTH_CLIENT_ID` are configuration and live in
`omni.ini` — never in Doppler. Doppler holds secrets only (`DO_API_TOKEN`,
`B2_*_KEY_*`, `GOOGLE_OAUTH_CLIENT_SECRET`, plugin passwords,
`SERVER_SECRETS_KEY`); see `packaging/doppler-inventory.md`. `omni provision`
never demands a domain from Doppler and never rewrites `omni.ini`.

`omni deploy <domain>` sets `OAUTH_REDIRECT_BASE = https://<domain>`, the matching
`OAUTH_ALLOWED_REDIRECTS = https://<domain>/` and, when Doppler carries it,
`GOOGLE_OAUTH_CLIENT_ID` in `/etc/omni/omni.ini`; `provision` scopes
`backup.ini` to `B2_PREFIX = backups/<domain>` so every customer isolates its
DB dumps, pre-migration dumps, audit archives, and backed-up paths in
`codega-backup`.

with secrets (`JWT_SECRET`, `GOOGLE_OAUTH_CLIENT_SECRET`,
`B2_*` keys) injected out of band via the secrets manager, rendered into the
secrets file. The `omni-rpms` dnf repo is open (no credentials in
`omni.repo`); RPMs are verified by GPG — see `packaging/REPO.md`.

## See also

- [Deployment](deployment.md) — how these are populated in the appliance.
- [Schema management](schema-management.md) — the operator-gated schema endpoints.
- [Files & storage](files-and-storage.md) — the storage adapters above.
