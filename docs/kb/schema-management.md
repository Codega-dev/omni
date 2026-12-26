# Schema management

The schema is the source of truth, and omni moves the database to match it. There
is no migration tool you run in lockstep with the binary, no generated SQL checked
into a repo, no app-vs-db version dance. Schema changes flow in over HTTP, get
applied through a dedicated DDL path, and the live engine hot-reloads in place.

This page is for operators and for clients (garnish) that drive schema changes. If
you just want to write a schema, see [Schema DSL](schema-dsl.md).

## The flow at a glance

```
DSL text ──▶ POST /schema/plan    ──▶ a diff (DDL steps), runs nothing
         ──▶ POST /schema/apply   ──▶ runs the DDL, records a schema_versions row,
                                       hot-reloads the engine
         ──▶ POST /schema/describe──▶ DSL → JSON table/field structure (no DB)
         ──▶ GET  /schema/dsl     ──▶ the DSL currently in force
```

`plan` is read-only — it introspects the live database, diffs it against the desired
shape, and returns the SQL it *would* run. `apply` actually runs that SQL in one
transaction, writes the new DSL to the `schema_versions` table, and calls
`eng.Reload` so the new GraphQL schema serves with no restart. Plans end with the
schema's `rename` row-convergence steps (see
[Schema DSL](schema-dsl.md#rename-blocks)) after the DDL — conditional `UPDATE`s —
but a rename row appears only when it would actually change rows: every surface that
renders `migration.Plan` omits zero-row renames, and a fully converged schema plans
as `NoOp` (zero steps).

Destructive ops need authorization, and there are two ways to give it.
`allowDestructive:true` (or `migrate apply --allow-destructive`) is the
explicit one: the operator owns the consequences, no backup traffic. Without
it, the migrator authorizes via backup
(see [Backup & recovery](backup-and-recovery.md#pre-migration-backups)):
a backup with a known key newer than the RPO (`OMNI_BACKUP_MAX_AGE`,
default `15m` — the same definition `/health/backup` uses for healthy)
is *cited* as the covering backup with zero dump and zero delay, the
steady-state prod path; otherwise one on-demand full backup is
*triggered* and authorizes on success. The daemon takes one backup at a
time, so a triggered one may queue behind a scheduled one; the apply waits
(up to `OMNI_BACKUP_TIMEOUT`, default `10m`) and cites the scheduled backup
if that lands fresh first. A client must keep the request open that long:
hanging up abandons the apply. Either way the apply response
carries the covering backup as `backup: {key, hash, at, uploaded}`
(`uploaded:false` = cited, nothing new landed), and the audit line
names its key. No daemon reachable (dev, or a box without backups)
keeps the old behavior: destructive ops are refused with `423`, naming
the flag. A daemon that is reachable but fails the backup fails the
apply outright — never DDL without the promised net. Boot self-migrate
follows the same chain unattended (cite-or-trigger, skip-with-warning
when there is no daemon or the backup fails); `SCHEMA_AUTO_MIGRATE=off`
remains the kill switch.

## The schema_versions table is the source of truth

Once the schema endpoints are wired (i.e. a DDL pool exists), the authoritative copy
of the schema lives in the database, not on disk:

```sql
create table if not exists schema_versions (
    id          bigserial   primary key,
    dsl         text        not null,
    hash        text        not null,   -- sha256(dsl), hex
    applied_by  text,                   -- apply: r.RemoteAddr; seed: "seed"
    applied_at  timestamptz not null default now()
);
```

`OMNI_SCHEMA_DIR` seeds the database and steers it afterwards. On first boot
the server seeds `schema_fragments` — one row per `*.dsl` in that directory,
named for the file — then merges them in name order and inserts the result
as the first row (`applied_by = "seed"`). On every boot after, disk and
recorded fragments reconcile per-fragment last-writer-wins: a file newer
than its fragment (dev edits, RPM replacements) is adopted, migrated, and
recorded; a fragment newer than its file (GUI pushes, approved plugin
vocabulary) is kept and the stale file is reported; a fragment with no
file is always preserved, so withdrawal stays explicit. See the boot
section below.

This keeps a full, hashed, timestamped history of every schema the server has ever
run, with the address that applied it.

## Fragments: who owns which tables

The recorded schema is a **set of named fragments**, not one text. `core` holds
omni's own vocabulary; a plugin that owns tables owns a fragment named for it.
The merge of them, in name order, is what gets planned, applied and recorded —
so `schema_fragments` is the desired state and `schema_versions` the history of
what was actually applied. Comparisons ignore comments and blank lines
(the lexer does too), and a fragment rewrite that changes no content
keeps its `updated_at` — so mechanical re-records never manufacture
"newer pushes" out of identical text, and the boot tiebreak below
compares real pushes against real edits.

Scope a submission to one fragment to change only that part:

```sh
curl -sS -X POST http://localhost:8080/schema/apply   -H "Authorization: Bearer ${OMNI_API_KEY}"   -d '{"fragment":"mci","dsl":"ticket Requirements { ... }"}'
```

The plan is of the resulting **merge**, never the fragment alone — a `ticket`
kind extends the core anchor and would not parse by itself.

Omitting `fragment` still means "here is the whole schema". Those submissions
are split back to their owning fragments rather than collapsed into `core`, so
a client that reads `GET /schema/dsl` and posts the text back round-trips
instead of duplicating every plugin-owned table. A block that disappears from
such a submission is dropped from whichever fragment held it, so a whole-schema
apply can still remove a table.

A block has exactly one owning fragment. A file that declares a block takes
it from any other fragment on adoption: when `mci.dsl` on disk starts
declaring a block a push had routed to `core`, boot moves the block to `mci`
(logging as `Tasks: core -> mci`) and drops `core` when nothing is left in
it. The same rule applies to per-fragment applies — a fragment that declares
a block takes it from whoever else holds it. A merge that still holds one
block in two fragments (only a database predating this rule can hold it)
fails naming both owners instead of a parse error.

A plugin announces its fragment at registration (`plugin.Plugin.Schema`). The
server records it as a proposal on `Plugins.proposed_schema` and
reports the plugin `needs-schema` until an operator applies it — plugins
propose, operators apply.

## Group fragments

A group may own tables of its own, without an operator in the loop. The
unit of that ownership is a **group fragment** named for the group's
**handle** (`Groups.handle`: lowercase letters and digits, starting with
a letter, 2-24 characters, no underscore). It lives in
`schema_fragments` like any other, has no disk file (the boot reconcile
already preserves file-less fragments), and merges in name order with
the rest. Nothing creates it ahead of time; the first apply to it
creates it.

**Owner columns.** `schema_fragments` carries `owner_kind` (`core`,
`plugin`, `group`) and `owner_id` (the group's uuid, the plugin's name,
empty for core), added by `EnsureSchemaFragments`. Ownership is read
from those columns (`schemaops.FragmentOwner`); no caller parses a name
for it. A core fragment is `core`/`core-*`; a plugin fragment keeps the
plugin's name and carries `owner_kind = plugin`.

**The boot reconcile** (`schemaops.ReconcileFragmentOwners`, run in
`loadSchemaIR`) backfills the columns for every row that has none:
`core`/`core-*` becomes core, `group:<uuid>` becomes a group fragment
with that id and is renamed to the group's handle when the group has
one (a group with no handle is left as it is, still refusing applies),
and anything else becomes a plugin named for the fragment. A group row
that already has its owner but still carries its `group:<uuid>` name is
renamed once its group has a handle. It is idempotent and logs each row
it changes.

**The handle.** A builtin hook on `Groups` refuses a handle that fails
the shape, or that `schemaops.ReservedNames` lists: a core table
(lowercased), the `core` family name, an existing plugin name, another
group's handle, a fragment's name. Setting a handle for the first time is
always allowed; once set, a change (or clearing it) is refused while a
fragment with `owner_kind = group` and `owner_id = <that group>` exists.
A group whose fragment predates handles recovers by setting its first
handle: its next apply under the handle moves the `group:<uuid>` row to
the handle's name (and the next boot reconcile does the same).

**One reserved-name list.** `schemaops.ReservedNames` is consulted in
three places, each for a name that is being taken for the first time:
the `Groups` hook above (a handle); plugin registration
(`pluginStore.NameMayRegister`: a first registration under a name with
no `plugins` row is refused naming the reserver, so a plugin cannot take
a core table's name or a group's handle); and the fragment apply
(`validateFragmentName` at plan and apply: a first apply creating a
plugin fragment under a reserved name is refused). A group fragment is
named for a handle the hook already checked, and a core fragment is
omni's own, so the apply check covers plugin fragments; a name that
already has a row or a recorded fragment keeps it.

**The gate.** `adminGate` admits the operator path for every request: a
bearer from a user holding `system_admin`. A second path applies only to
`POST /schema/plan` and `POST /schema/apply` whose `fragment` is
owned by a group: the caller authenticates as a user, and the permission
engine answers `Authorize(user, resource "schema", action "write",
target path = that group's ltree path)`. The gate resolves the owner
from the fragments table when the fragment exists and from
`Groups.handle` when it does not yet. A request naming `group:<uuid>` is
refused (fragments are named by handle), and a group with no handle is
told to set `Groups.handle`. `schema` is a pseudo-resource
like `handler:<name>`; a role granted `write` on it in group G, or in an
ancestor of G, may alter G's fragment and every descendant group's.
`read` on `schema` is not needed: `GET /schema/dsl` is already open to
any authenticated client. `describe` stays operator-only.

**What a group fragment may contain** (checked at plan and apply, after
parse, before merge; every failure names the block and the rule):

1. only `table` blocks and `rename` blocks for its own tables (no
   `ticket`, `series`, `file`);
2. every table carries `@scoped` (the parser already requires
   `group_id ->Groups.id` with it);
3. a foreign key may target a table in the same fragment or a core
   table; never a plugin fragment, never another group's fragment.
   Core and plugin fragments may not reference a group fragment (the
   existing direction rule, now enforced at apply time for runtime
   fragments by `CheckFragmentReferences`, rather than only by the disk
   layout tests);
4. a block name must not collide with any block in any other fragment.
   The one-declaration rule already fails the merge; this check runs
   first so the message says `acme_Orders is declared by core` instead
   of a parse error. Block names stay global; with rule 5 a collision
   can only be with core, a packaged plugin or the same fragment, and
   the message still names the owner;
5. every `table` and `rename` block is named `<handle>_<Table>`, where
   `handle` is exactly the fragment name and `Table` is
   `[A-Z][A-Za-z0-9]*` (no underscore in either part):
   `block "Notes" in fragment "acme": tables in a group fragment are
   named <handle>_<Table>, e.g. acme_Notes (rule 5)`. One function,
   `schemaops.CheckOwnerPrefix(frag, exempt)`, serves group fragments
   and the plugin-fragment apply path; core and packaged plugins are
   exempt. `Plugins.packaged` is written by `trustOnInstall`, the
   roster's trust-on-install statement, which the baseline seed, every
   drop-in and dev checkout discovery (`plugins/` and the official
   sibling checkouts in `OMNI_DEV_SIBLING_PLUGINS`, such as `../mci`) run
   under `PLUGIN_TRUST=packaged`; a plugin that only registers (a remote
   third-party plugin approved by an operator, never installed by the
   roster) is not packaged, and neither is a rejected one. The
   lowercase forms the engine derives need no change: `acme_Notes` is
   table `acme_notes`, events `acme_notes.inserted`, permission
   resource `acme_notes`.

**Destructive ops in a group fragment** follow the same
backup-authorised chain as every apply. `allowDestructive: true` is
honoured only on the operator paths; a group caller's request with it
set is refused with the message naming the flag as operator-only.
Dropping a user table or column therefore always has a covering backup.

**Grants follow the apply**, mirroring plugin approval: after a
successful group-fragment apply the server grants `read`, `write`,
`delete`, `subscribe` on every table the fragment declares to the role
the caller applied under (the role whose `schema write` rule
authorised the request, deepest first when several match), and revokes
those grants from that role for tables the fragment no longer declares.
Other roles reach the tables through the normal rule editor. `@scoped`
still gates every row by membership.

**Audit.** The `schema.apply` line carries the fragment name and, for a
group fragment, the acting user id instead of the remote address alone.

**Fragment listing for clients.** `GET /schema/fragments` (normal auth)
returns `[{name, kind: core|plugin|group, owner: {kind, id}, groupId?, dsl,
canAlter}]`, where `owner.id` is the group's uuid or the plugin's name (empty
for core), `groupId` repeats it for a group fragment, and `canAlter` is the
gate's answer for the caller.
`GET /schema/dsl?fragment=<name>` returns one fragment's text. These
are what a client patches textually; without them a client has only the
merged text.

## Self-migrate and bootstrap on boot

A fresh deploy comes up ready with no out-of-band step. On boot the server:

1. **Loads the schema** (`loadSchemaIR`). When a DDL pool is configured it ensures
   `schema_versions` exists, loads the latest DSL (seeding from disk on first boot),
   and — unless `SCHEMA_AUTO_MIGRATE=off` — runs **self-migrate**: `schemaops.Apply`
   against the live DB so the database is brought up to match the recorded DSL.
    A non-destructive plan applies with one `Info` line,
    `self-migrated schema on boot`, whose `ops` counts the plan's steps and
    whose `steps` names them (the first eight, then `+N more`); a rename step
    that carries a row count is logged with its `(N rows)` description.
    A boot whose plan is `NoOp` logs nothing at all. A rename row (`rename`
    block) appears in a plan only when it would change rows — every surface
    that renders `migration.Plan` (the shipped `migrate apply`,
    `POST /schema/plan` and `schema_plan`) omits zero-row renames, and a fully
    converged schema plans as `NoOp` (zero steps).
   A *destructive* plan is backup-authorized on boot exactly like an operator
   apply: a fresh covering backup (cited when fresh, triggered when stale)
   permits it, logged with the covering key. With no backup daemon the drift
   is logged at `Warn` — naming the refused ops and the exact remediation
   (`POST /schema/apply {allowDestructive:true}` or
   `migrate apply --allow-destructive <schema-dir>`) — and skipped; a broken
   daemon also skips rather than failing boot. Starting the server itself
   with `--allow-destructive` (`go run ./cmd/omni --allow-destructive`)
   permits boot applies directly with no backup traffic — same meaning as
   the flag elsewhere, intended for dev. Boot is never failed by drift
   or by backups, only by a genuine apply error. Disk edits are adopted
   by this same path (see above): a reboot is what picks up file
   changes, and adoption commits only on successful migrate.
2. **Self-bootstraps the auth tables** (`bootstrap.Run`) — root group, roles,
   permissions — idempotently, a no-op once seeded.

This is the "one self-migrating binary" bet from [Philosophy](philosophy.md) made
concrete: the same binary that serves traffic also reconciles the database to its
schema at startup.

## The operator gate

The mutating schema routes are operator-only. They mount whenever
`SCHEMA_ENDPOINTS` is on (the default), and the gate
behind them admits the operator credential:

| Route | Method | Gated by | Purpose |
|---|---|---|---|
| `/schema/plan` | POST | operator bearer (a system admin's own credential) | diff only, runs nothing |
| `/schema/apply` | POST | operator bearer (a system admin's own credential) | run DDL + record + reload |
| `/schema/describe` | POST | operator bearer (a system admin's own credential) | DSL → JSON, no DB |
| `/schema/dsl` | GET | normal auth (any authenticated client) | the DSL in force |

A bearer from a user holding `system_admin`
in the root `system` group passes; a bare
`Bearer ` header or any other non-operator bearer answers **401**.
Name the first operator with `omni admin grant --email` (see
[Auth & identity](auth-and-identity.md#operators)) and call the routes
with that person's credential (an API key or session JWT).

`/schema/dsl` is deliberately *not* operator-gated — it sits on the same authenticated
chain as `/query`, so any authenticated client can discover what the server offers,
but only an operator can change it.

## The DDL pool vs the runtime pool

omni keeps two connection pools:

- **Runtime pool** (`DATABASE_URL`) — the role the engine serves DML with: selects,
  inserts, updates, deletes. In the appliance deployment this is the `omni-app` peer
  role, which also owns the database.
- **DDL pool** — used by the `/schema/*` endpoints and self-migrate to run
  `CREATE TABLE`, `ALTER`, indexes, FKs. By default it **is** the runtime pool
  (omni-app owns the DB, so it can do its own DDL). Set `MIGRATE_DATABASE_URL` to
  point DDL at a separate, more-privileged role when you want that privilege boundary.

With `SCHEMA_ENDPOINTS=off` the schema endpoints don't mount and the schema
loads straight from disk — the pre-HTTP fallback.

## Atomic hot-reload

A successful `apply` calls `eng.Reload(newIR)`, which swaps the engine's schema in
place. The swap is atomic:

- New `/query` requests immediately see the new schema.
- **In-flight WebSocket subscriptions keep their existing schema** until they
  reconnect — a live subscriber is never yanked mid-stream by a schema change.

`apply` also serializes itself with a Postgres advisory lock so two operators can't
apply concurrently; if it can't take the lock it returns **503**. The boot
self-migrate takes the same lock, so two boots — or a boot racing an operator
apply — serialize instead of failing the loser with a unique violation on the
ticket read views. If the DDL
succeeds but the reload fails, apply still returns 200 but with
`reloadRequired: true` and a `reloadError` — the database changed, but the running
engine needs a restart to pick it up.

## Destructive changes

A diff that drops a table or column, narrows a type, or adds a `NOT NULL` without a
default is **destructive**. By default apply refuses it and returns **423 Locked**.
To permit it, send `allowDestructive: true`. Destructive ops are reported in the
plan with `"destructive": true` on each affected step and `"destructive": true` at
the top level, so a client can warn before it applies.

### Dropping the superseded transition columns

`core-tickets.dsl` drops `WorkflowTransitions.actor_kind`, `auto_fire` and
`plugin_user_id` (the `roles` list replaced them) and makes `roles` a non-null
`jsonb` defaulting to `[]`. On an existing database that is a destructive diff.
What happens and what an operator does:

1. **Nothing to move by hand.** Before the schema is loaded, boot runs
   `ticketmigrate.BackfillTransitionRoles` on the DDL pool: while `actor_kind`
   and `auto_fire` still exist it adds `roles` if missing and fills every null
   list from the old pair. No row reaches the drop with a null list.
   `plugin_user_id` is discarded; nothing reads it (the edge's `roles` decide
   who may cross).
2. **Boot applies the drop only when authorised**, like any destructive drift
   (see [Self-migrate and bootstrap on boot](#self-migrate-and-bootstrap-on-boot)):
   with a covering backup from the backup daemon, or when the server was
   started with `--allow-destructive`. Otherwise boot logs
   `self-migrate skipped: refusing destructive ops at boot`, naming the drops,
   and keeps serving the **recorded** schema — the old columns stay, and so does
   every other change in the same disk adoption, until the drift is applied.
3. **To apply it** on such a database, an operator runs one of:
    `POST /schema/apply {"allowDestructive": true}` with the new DSL (an
    operator bearer — a system admin's own
    credential), `migrate apply --allow-destructive <schema-dir>`, or
    restarts once with `--allow-destructive`. The backfill has already run by
   then (it runs on every boot while the old columns exist), so the drop loses
   no role information.
4. **Check** before applying that `SELECT count(*) FROM workflowtransitions
   WHERE roles IS NULL` is `0` (the backfill ran), and afterwards that
   `\d workflowtransitions` shows no `actor_kind`, `auto_fire` or
   `plugin_user_id`.

### Moving description to the Tickets anchor

`core-tickets.dsl` adds `description` to the `Tickets` anchor and drops it
from `ticket TemplateTickets`. Every kind keeps a single `description` column
through the flattened read view (anchor ∪ extension). On an existing database
that is a destructive diff for the extension column. What happens and what an
operator does:

1. **Nothing to move by hand.** Before the schema is loaded, boot runs
   `ticketmigrate.BackfillAnchorDescription` on the DDL pool: it adds
   `tickets.description` if missing and, for every ticket extension table in
   the live database that carries a `description` column, sets
   `tickets.description` from it where the anchor value is null and the
   extension value is not. No row reaches the drop with an uncopied body.
2. **Boot applies the drop only when authorised**, like any destructive drift
   (see [Self-migrate and bootstrap on boot](#self-migrate-and-bootstrap-on-boot)):
   with a covering backup from the backup daemon, or when the server was
   started with `--allow-destructive`. Otherwise boot logs
   `self-migrate skipped: refusing destructive ops at boot`, naming the drops,
   and keeps serving the **recorded** schema — the old columns stay, and so does
   every other change in the same disk adoption, until the drift is applied.
3. **To apply it** on such a database, an operator runs one of:
   `POST /schema/apply {"allowDestructive": true}` with the new DSL (an
   operator bearer — a system admin's own credential), `migrate apply
   --allow-destructive <schema-dir>`, or restarts once with
   `--allow-destructive`. The backfill has already run by then (it runs on
   every boot while the extension columns exist), so the drop loses no text.
4. **Check** before applying that `SELECT count(*) FROM <kind>_data d JOIN
   tickets t ON t.id = d.id WHERE d.description IS NOT NULL AND
   t.description IS NULL` is `0` (the backfill ran), and afterwards that
   `<kind>_data` no longer carries `description`.

## Request and response shapes

`plan` and `apply` take the same body:

```json
{ "dsl": "table Notes { id uuid pk default(gen_random_uuid()) }", "allowDestructive": false }
```

and return:

```json
{
  "steps": [ { "description": "create table notes", "sql": "CREATE TABLE notes ( ... )", "destructive": false } ],
  "destructive": false,
  "noOp": false,
  "reloaded": true
}
```

`noOp` is true when the diff is empty (and, for apply, the DSL text is unchanged).
`reloaded` (apply only) is true when the live engine picked up the new schema;
`reloadRequired` / `reloadError` appear when it didn't.

`describe` takes just `{"dsl": "..."}` and returns a structural view for clients —
tables, fields, types, PKs, FKs, enum values, filter/sort flags — without the client
needing to import any omni Go package:

```json
{ "tables": [ { "name": "Notes", "isFile": false, "isSeries": false,
  "fields": [ { "name": "id", "type": "uuid", "pk": true },
              { "name": "group_id", "type": "uuid", "fk": { "table": "Groups", "field": "id" } } ] } ] }
```

## Working curl examples

The examples below pass a signed-in operator's API key
(`$OMNI_API_KEY`). Plan a change (read-only — see
what would run):

```sh
curl -sS -X POST http://localhost:8080/schema/plan \
  -H "Authorization: Bearer $OMNI_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"dsl": "table Notes { id uuid pk default(gen_random_uuid())\n  title text filter\n  @timestamps }"}'
```

Apply it (runs the DDL, records the version, hot-reloads):

```sh
curl -sS -X POST http://localhost:8080/schema/apply \
  -H "Authorization: Bearer $OMNI_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"dsl": "table Notes { id uuid pk default(gen_random_uuid())\n  title text filter\n  @timestamps }"}'
```

Apply a destructive change (drop a column, narrow a type) — opt in explicitly:

```sh
curl -sS -X POST http://localhost:8080/schema/apply \
  -H "Authorization: Bearer $OMNI_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"dsl": "...", "allowDestructive": true}'
```

Describe a DSL (no DB, for client inspection):

```sh
curl -sS -X POST http://localhost:8080/schema/describe \
  -H "Authorization: Bearer $OMNI_API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"dsl": "table Notes { id uuid pk }"}'
```

Read the DSL currently in force (normal auth, not the operator gate):

```sh
curl -sS http://localhost:8080/schema/dsl -H "Authorization: Bearer $API_KEY"
```

## The migrator CLI (cmd/migrate)

The HTTP `apply` route replaces the old out-of-band migrator for normal operation.
The standalone `migrate` binary still exists for the rare case where you want to
apply DDL without going through a running server (or with a separate DDL role):

```
migrate apply [--allow-destructive] <schema-dir>
```

It targets `DATABASE_URL`, reads `*.dsl` from `<schema-dir>`, regenerates the
`generated/` tree, then runs the same introspect → diff → apply migrator in one
transaction. Without `--allow-destructive` it refuses on the first destructive op
(exit 1). It does **not** signal a running server — restart the server, or just use
`/schema/apply`, which reloads for you.

## Under the hood: how the diff is computed

The plan/apply core lives in `internal/schemaops` over `gen/migration`:

- `migration.Introspect` reads the live database's current shape.
- `migration.BuildDesired` turns the parsed DSL into the target shape.
- `migration.Diff` produces an ordered list of operations: **drops** first (FKs →
  checks → indexes → columns → PKs → tables), then **alters**, then **creates**
  (tables → columns → PKs → indexes → FKs → checks), so endpoints always exist when
  a dependent object is created.

The diff is purely structural and compares by *shape*, not by name — so a rename
is drop plus add unless the schema declares it with a `rename … column` or
`rename … table` line (see [Schema DSL](schema-dsl.md#rename-blocks)), which
the planner applies as value-preserving `RENAME COLUMN`s before the diff runs,
and table renames as `RENAME TABLE`s plus identity `UPDATE`s across the core
kind/name tables. `apply` runs the whole plan inside
`migration.Migrate`'s single transaction: any failure rolls back atomically.

## See also

- [Configuration](configuration.md) — `MIGRATE_DATABASE_URL`,
  `OMNI_SCHEMA_DIR`, `SCHEMA_AUTO_MIGRATE`, `SCHEMA_ENDPOINTS`.
- [Integrating with omni](integrating-with-omni.md) — the garnish `schemaadmin`
  client that drives plan/apply/describe.
- [Deployment](deployment.md) — how the self-migrating binary ships as an appliance.
- [Schema DSL](schema-dsl.md) — the language these endpoints take.
