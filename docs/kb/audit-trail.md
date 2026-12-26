# Audit trail

Every change omni serves is recorded in **`AuditEvents`** (`schema/core-audit.dsl`):
a server-owned, append-only table that answers *who did what, to which row,
when* — the shared compliance substrate for HIPAA audit controls, SOC 2
CC7/CC8, and GDPR breach forensics. Build it once; all frameworks cash it.

The GUI binds it like any other DSL table, but the **server is its sole
writer**: bootstrap grants `system_admin` read + subscribe only, and every
row is written through SQL underneath GraphQL. Each trail row announces
itself as an `auditevents.inserted` event carrying the trail row's id, so
an `auditEventsEvents` subscription refreshes a live trail view. The trail
never re-announces the mutation it recorded: the mutated table's own
`<table>.<action>` event is published by the mutation resolver, with the
mutated row's id, and a denial produces a trail event only — the refused
table's subscribers are not woken. See
**[Subscriptions & events](subscriptions-and-events.md)** for the event
model and **[Permissions & scoping](permissions-and-scoping.md)** for the
grant model.

## How changes are tracked

Capture lives in **one place**: the engine hook registry
(`internal/engine/audit.go`, `RegisterAuditHooks`). AfterCreate,
AfterUpdate, and AfterDelete are registered for **every table with no
opt-out** — an audit trail with holes is decoration. The trail table
itself is the only skip (it never audits itself, so status reads never
mutate).

| What happens | Trail row |
|---|---|
| `createX` mutation | `action=create`, `after` = new row |
| `updateX` mutation | `action=update`, `before` + `after` |
| `deleteX` mutation | `action=delete`, `before` only |
| Read of an `@audited` table | `action=read`, no snapshots |
| Permission denial | `action=deny`, `result=denied`, reason in `message` |
| Login success / failure (SSO) | `action=login`, `result=ok` / `denied`, with IP |
| Empty account name filled in at sign-in | `action=update` on `users`, `before` / `after` the name, `source=auth`, the provider in `message` |
| Fresh sign-in completed / refused | `action=signing.proof.mint`, `result=ok` / `denied`, with the proof's id, never the proof |
| Signing proof used / refused on a plugin call | `action=signing.proof.use`, `result=ok` / `denied` |
| API-key issuance | `action=apikey.issue` |
| `/plugins/kill`, `/schema/apply` | `action=plugin.kill` / `schema.apply` |
| Plugin config announcement | `action=plugin.config` |
| Bootstrap / service-account creation | `action=bootstrap.user` |

Denials are recorded **inside the permission check**, not in an
after-hook: a denied request short-circuits the hook chain, so no
after-hook would ever see it. Failed access attempts are what auditors
ask for first. Role/permission grants and API-key revocation flow
through ordinary GraphQL mutations, so the central capture already
covers them — no separate instrumentation needed. The full surface is
pinned by a route table (`adminAuditRoutes` in `cmd/omni/audit.go`) with
a test that fails the build if any admin handler drops its recorder
call.

Each row carries `actor_id` / `actor_kind` (`human` | `plugin` |
`system`) / `actor_name`, the lowercased `resource_type`, the row id as
a canonical UUID string, `group_id` when known, `result`
(`ok` | `denied`), `message`, `source`
(`graphql` | `direct` | `ws` | `auth` | `admin` | `mcp`), `request_ip`, and
`origin` (always `engine` in v1 — see below), and `via_id`.

`via_id` is the plugin identity that made the change for the actor under a delegated
token, and null otherwise. When a plugin handler calls omni as its caller
(`plugin.AsCaller`, see [Auth & identity](auth-and-identity.md) "Delegated tokens"), the
row records the person as `actor_id` and the plugin as `via_id`, so the trail answers both
"who was this done for" and "which plugin did it". `auditActor` reads it from
`auth.User.Actor`; every engine write (mutations, denials, record-mode observations)
passes it as the insert's last parameter. The column is nullable and filterable, so boot
self-migrate adds it to an existing trail without a backup.

## Secrets never land in the trail

Snapshots are redacted **before the row is built** through a
table-driven list (`auditRedactedColumns`): password hashes, API-key
hashes, and plugin config/secrets. Plugin config redacts per-key via
its `config_secrets_set` marker, so non-secret config stays readable.
One test per redaction entry.

## Reads are gated: `@audited`

Write capture has no opt-out. Read capture is gated by the **`@audited`**
directive (default off): full read-accounting is what HIPAA wants for
ePHI, but recording every read of every table is a write-amplification
footgun. Mark only the tables whose reads are evidence.

```
table PatientNotes {
  ...
  @audited
}
```

The legacy `@audit` directive (which emits the old `audit_log`
infrastructure table) is unrelated and predates this trail; see
[Directives](directives.md).

## Plugins can never write the trail

Audit is engine core, never a plugin: a plugin cannot see permission
denials, hook decisions, or auth events (all happen below the GraphQL
layer), is an untrusted principal writing its own compliance record,
and creates an availability chicken-and-egg. The `origin` column
reserves the v2 append API for domain-narrative rows ("mci triaged bug
X"): when built, the server will force `actor` to the caller's own
verified identity and set `origin=plugin-annotated`, and plugins will
never modify, delete, or write as anyone else. Until then the column
exists and nothing more.

## Retention: hot partitions, cold B2, one number

HIPAA-scale retention on an unpartitioned table is a future outage, so
`auditevents` is RANGE-partitioned by month on `occurred_at` from day
one (the DSL has no partition syntax; `ensureAuditPartitions` converts
and pre-creates on boot). The lifecycle is shared with the
**[backup strategy](backup-and-recovery.md)**:

```
attached partitions (hot, fast forensics)
  → DETACH past the window (server boot; never DELETE-sweep)
  → CSV dump → B2 upload → verify → local DROP (omni-backup agent, daily)
  → B2 prune past the window
```

A detached `auditevents_YYYY_MM` table with no partitioned parent *is*
the pending-archival queue; the local DROP happens only after a
verified upload. Both windows default to **7 years**
(`AUDIT_RETENTION_YEARS`, `AUDIT_ARCHIVE_RETENTION_YEARS`) — one number
everywhere, bounded at every layer, configurable upward for legal hold.
The CSV matches `GET /audit/export` column-for-column, so cold months
stay auditor-readable without a database; re-attach for live queries is
a manual download-and-load.

## Cost model

One trail row ≈ ~300B envelope + full-row JSON snapshots (updates store
before *and* after). At ~1KB/row, a million mutations a day is ~1GB a
day, ~2.5TB over 7 years pre-compression — TOAST compresses repetitive
JSON well, so disk is typically a fraction of that. Reads are the lever
that would explode this (10–100× write volume), which is why `@audited`
defaults off. No GIN indexes exist on the snapshot columns, by rule.

## Failure policy

Bounded synchronous writes (5s, mirroring the registration timeout)
that log-and-continue into the `audit_dropped_total` metric:
availability over fail-closed, with the tradeoff visible. A missing
table (e.g. `SCHEMA_AUTO_MIGRATE=off` before the schema lands) degrades
the same way.

## Follow-ups (deliberately not v1)

- A dedicated read-only **auditor role** (today only `system_admin` reads).
- The v2 plugin **append API** (`origin=plugin-annotated`).
- A periodic partition-creation scheduler for servers that run months
  without a restart (today: three months pre-created per boot).
- A garnish viewer card (today: GraphQL binding + CSV export).
- Retiring the dormant `audit_log` / `internal/audit` writer the old
  `@audit` directive grew.
