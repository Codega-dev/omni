# Directives

Directives are the `@` lines inside a block. They change a table's behavior
*generically* — every directive applies to any block of the right kind, none is
keyed on a table name or a value. That is the rule the server holds to: a behavior
earns a directive only if it is generic; a per-table special case belongs in a
plugin or the consumer, never here ([Philosophy](philosophy.md)).

This page covers every directive (`applyDirective` in `gen/parser/parser.go`), the
field-level `validate(...)` modifier, and the three block keywords. For each:
what it does, what it generates, and an example. The directive names and argument
shapes below are exactly as the parser accepts them.

A directive line is valid only inside a block, and some directives are valid only on
a particular block kind — a `series`-only or `file`-only directive on the wrong kind
of block is rejected at parse time.

## Block keywords: `table` vs `file` vs `series`

The keyword that opens a block decides its kind (`gen/parser/lexer.go`):

| Keyword | What it is |
|---|---|
| `table` | an ordinary table. |
| `file` | a file-storage table — backs uploads/downloads through a storage adapter. Sets `TableDef.File`. |
| `series` | a TimescaleDB hypertable for time-series data. Sets `TableDef.Series`. See [Aggregates & series](aggregates-and-series.md). |

`file` and `series` are mutually exclusive. A `file` block carries extra required
columns and the file-only directives below; a `series` block requires a `time`
anchor field and accepts the series-only directives. The rest of this page details
the directives grouped by where they apply.

## Table-level directives (any block)

### @timestamps

Adds `created_at` and `updated_at` columns, both `timestamptz default(now())`, to
the table — unless the table already declares them (`expandTimestamps` in
`parser.go`). Lifting this into the parser means every downstream generator sees the
timestamp columns as ordinary fields. The `default(now())` lets an INSERT omit them.

Every update the engine writes sets `updated_at` to the database's `now()`, so it
is the time of the row's last change. A patch that names `updatedAt` keeps the value
it gives. Two updates leave it alone: descendants whose `path` moves with a
reparented row, and a `TicketComments` update that does not write `body`. For a
typed ticket it is the shared `Tickets` row's, and a change to the kind's own
columns moves it too. SQL written outside the engine must set it itself.

```
table Plans {
  id    uuid  pk  default(gen_random_uuid())
  name  text      unique  filter

  @timestamps
}
```

### @scoped

Marks the table as belonging to a group: a caller sees only rows in their groups,
and an unauthenticated request sees nothing. `@scoped` **requires** a `group_id`
foreign key — the parser rejects a `@scoped` table without one
(`validate.go`, `validateTable`). Scoping is default-deny and enforced in the
engine's hooks across lists, single-row reads, creates, updates, and deletes, so no
resolver path can forget the check.

```
file Files {
  id        uuid  pk  default(gen_random_uuid())
  group_id  uuid      ->Groups.id
  ...
  @scoped
}
```

See **[Permissions & scoping](permissions-and-scoping.md)** for how `@scoped`,
groups, roles, and ACLs combine into the access-control model.

### @permissions(read: ROLE, write: ROLE)

Sets the default read and write roles for the table. Both keys are required — the
parser rejects a `@permissions` with only one (`parsePermissions`). The roles feed
the permission engine; see [Permissions & scoping](permissions-and-scoping.md).

```
@permissions(read: member, write: admin)
```

### @audit

Marks the table so its mutations are written to the audit log.

```
@audit
```

### @audited

Marks the table so its **reads** are recorded in the compliance trail
(`AuditEvents`), alongside the always-on write capture. Default off:
recording every read of every table is a write-amplification footgun,
so opt in only tables whose reads are evidence (e.g. ePHI). The trail
itself is never `@audited` — viewing it must write nothing. See
**[Audit trail](audit-trail.md)**.

```
table PatientNotes {
  ...
  @audited
}
```

### @unique(col_a, col_b, ...)

A composite (multi-column) unique constraint. Requires **at least two** columns —
single-column uniqueness uses the field-level `unique` modifier, and accepting a
one-column form here would invite drift between the two spellings
(`parseCompositeUnique`). Each named column must exist on the table. A table may
carry several `@unique` directives.

```
table OAuthIdentities {
  id        uuid  pk  default(gen_random_uuid())
  provider  text      filter
  subject   text

  @unique(provider, subject)
}
```

## File-block directives (`file` only)

A `file` block must declare three server-managed columns the engine relies on
(`validateFile` in `validate.go`): `storage_key text hidden`, `confirmed_at
timestamptz ?`, and `size_bytes int`. The directives below configure the storage
behavior on top of that. See **[Files & storage](files-and-storage.md)** for the
full upload/download flow.

### @storage(adapter, key=value, ...)

**Required** on a file block. The first positional argument is the storage adapter
name (e.g. `backblaze`, `s3`, `local`); the remaining `key=value` pairs are passed
through verbatim to that adapter's factory (`parseStorageDirective`). The parser
does not verify the adapter exists — that check happens when the engine constructs
the storage instance at startup.

```
file Files {
  ...
  @storage(backblaze, bucket=garnish, region=us-east-005, prefix=garnish)
}
```

Drive byte-storage mode (omni owns the bytes; default is the reference
picker flow):

```
@storage(drive, mode=bytes, folder=<drive-folder-id>)
```

A file block may declare **more than one** `@storage` (distinct adapters; a
duplicate adapter is rejected). When it does, the parser injects a
`kind text filter` column, and the engine writes the chosen adapter's name into it
at upload time so it can dispatch reads to the right backend (`expandFileKind` in
`parser.go`). A single-storage block gets no `kind` column.

Every file block also gets an injected `supersedes_id uuid ? filter`
self-FK (`expandFileVersions`): `requestUpdate` writes the parent row's id
there, which is how version chains and the `/files/` route's "current"
resolution work. A DSL-declared `supersedes_id` is respected as-is.

### @maxsize(size)

Caps a single uploaded file's size. The argument is a shorthand
`<count><unit>` with unit `b`, `kb`, `mb`, or `gb` (1024-based) — `@maxsize(50mb)`,
`@maxsize(1gb)`, `@maxsize(500kb)` (`parseMaxSizeDirective` → `parseByteSize`).
Absent, there is no limit.

```
@maxsize(50mb)
```

### @mimetypes(type/subtype, type/*, ...)

Whitelists the allowed Content-Type values. Each entry must contain a `/`; a
wildcard subtype is honored (`image/*` matches `image/png`)
(`parseMimetypesDirective`). At least one type is required. Absent, any type is
allowed.

```
@mimetypes(image/png, image/jpeg, application/pdf)
```

## Series-block directives (`series` only)

These configure a hypertable's retention and continuous aggregates. They are
detailed in [Aggregates & series](aggregates-and-series.md); summarized here for
completeness:

| Directive | Effect |
|---|---|
| `@retain(interval)` | raw-tier retention window, e.g. `@retain(7d)` (`parseRetainDirective`). |
| `@aggregate(bucket=I, retain=I, from=tier)` | a continuous-aggregate tier; `bucket` is required, `retain` and `from` optional (`from` defaults to `raw`) (`parseAggregateDirective`). |

Both are rejected on a plain `table` or `file` block.

## Field-level: `validate(...)` — validation rules

`validate(...)` is a field modifier, not a table directive, but it is the schema's
declarative validation surface so it belongs alongside the directives. It attaches
named rules that run as a built-in `before_create` / `before_update` hook; the
engine collects every failure across every field and returns them together, so a
client can display all errors at once (`registerValidation` in
`internal/engine/builtin_hooks.go`).

Syntax: a comma-separated list, each entry `name` or `name=arg` /
`name=arg1 arg2 ...` (`parseValidateRules`):

```
email   text  validate(required, email)
age     int   validate(gte=0, lte=120)
status  text  validate(oneof=draft submitted approved)
```

The rule-name vocabulary is **closed** — the parser rejects an unknown rule name
(`knownValidateRules` in `validate.go`) so the engine never silently skips a rule.
The recognized rules:

- **Presence:** `required`, `required_if`, `required_with`
- **Format:** `email`, `url`, `uuid`, `alpha`, `alphanum`, `numeric`, `regexp`
- **Numeric / length bounds:** `gt`, `gte`, `lt`, `lte`, `min`, `max`, `len`
- **Membership / substring:** `oneof`, `contains`, `startswith`, `endswith`
- **Cross-field:** `eqfield`, `nefield`, `gtfield`, `ltfield`
- **Date / time bounds** (on `date` / `time` / `timestamptz` columns): `before`,
  `after`, `mindate`, `maxdate`, `disablepast`, `disablefuture`, `beforefield`,
  `afterfield`

Each rule's arguments are recorded as supplied and interpreted by that rule's
runtime function — a bare `email` takes no args; `min=3` takes one; `oneof=draft
submitted approved` takes three.

## See also

- [Schema DSL](schema-dsl.md) — the grammar these directives fit into.
- [Permissions & scoping](permissions-and-scoping.md) — `@scoped` and
  `@permissions` in the access-control model.
- [Files & storage](files-and-storage.md) — `@storage`, `@maxsize`, `@mimetypes`,
  and the upload flow.
- [Aggregates & series](aggregates-and-series.md) — `@retain` and `@aggregate`.
- [Hooks & lifecycle](hooks-and-lifecycle.md) — how validate rules run as a
  built-in hook.
