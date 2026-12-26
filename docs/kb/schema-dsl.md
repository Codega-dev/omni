# Schema DSL

The schema DSL is the source of truth. You write tables; omni parses them into an
IR, builds a GraphQL schema and the SQL from that IR, and serves the API. There is
no model layer, no migration script, no generated code to check in — the DSL *is*
the definition.

This page is the canonical reference for the DSL's surface: file structure, table
blocks, field lines, modifiers, directives, and the grammar. It is implemented
exactly as `gen/parser` parses it; where this page and the parser disagree, the
parser wins and this page is the bug.

garnish emits this DSL from its UML diagrams; plugin authors read it to understand
the shape of the tables they query. Either way, the rules below are the contract.

## File structure

A DSL file is a sequence of lines. The lexer (`gen/parser/lexer.go`) classifies
each line, and the parser (`gen/parser/parser.go`) assembles them. Each line is one
of:

- **blank** — empty or whitespace only; ignored.
- **comment** — first non-whitespace character is `#`; the whole line is ignored.
  Comments occupy a whole line — there are no end-of-line comments.
- **block open** — `table NAME {`, `series NAME {`, `file NAME {`, `ticket NAME {`,
  `rename NAME {`, or `channel NAME {`.
- **block close** — `}` alone on the line.
- **directive** — begins with `@`; valid only inside a block.
- **field** — anything else; valid only inside a block. Inside a `rename` block the
  lines are `match` / `set` / `since` instead of fields (see Rename blocks); inside
  a `channel` block the only line is `access` (see Channel blocks).

Leading and trailing whitespace on every line is ignored, as is a trailing `\r`
(so CRLF files parse).

There are three kinds of block. They share the field and directive grammar; they
differ in what extra structure and validation they carry:

| Keyword | IR | What it is |
|---|---|---|
| `table` | plain `TableDef` | an ordinary table — the common case. |
| `series` | `TableDef.Series` set | a TimescaleDB hypertable; see [Aggregates & series](aggregates-and-series.md). |
| `file` | `TableDef.File` set | a file-storage table; see [Files & storage](files-and-storage.md). |

`series` and `file` are mutually exclusive — a block is one or the other or
neither. This page covers the shared grammar and plain tables; the series- and
file-specific directives are detailed in [Directives](directives.md) and their
dedicated pages.

Two further block kinds declare no table: `rename` (row history, below) and
`channel` (an ephemeral pub/sub channel and who may use it, below).

## Table blocks

```
table NAME {
  <field and directive lines>
}
```

`NAME` must be a single identifier (`[A-Za-z_][A-Za-z0-9_]*`) and unique within the
file. These names are reserved — the GraphQL and Relay layers use them for their
own types — and may not be used as a table name: `Query`, `Mutation`,
`Subscription`, `Schema`, `PageInfo`, `Node`.

The block header must end with `{`, and a block must be closed with a `}` on its own
line before another block opens. The table name becomes the GraphQL object type
name verbatim; query and mutation field names are derived from it (`Notes` →
`notes`, `notesByID`, `createNotes`, …) — see [Queries & filtering](queries-and-filtering.md)
and [Mutations](mutations.md).

## Field lines

```
NAME TYPE [MODIFIER ...] ["DESCRIPTION"]
```

The first token is the field name (an identifier, unique within the table); the
second is the type; any remaining tokens are modifiers, in any order; a trailing
double-quoted string is the field's description (it becomes the GraphQL field
description). A field line needs at least a name and a type.

### Tokenization

Tokens are whitespace-separated, with two exceptions (`tokenizeField`):

- A balanced `(...)` group keeps the whitespace inside it within one token, so
  `enum(a, b, c)`, `default(now())`, `check(amount > 0)`, and
  `validate(min=3, max=120)` are each a single token. A single-quoted literal
  inside the parentheses is treated opaquely, so a `)` within it does not close the
  group — `check(effect in ('allow','deny'))` works.
- A `"..."` quoted string is a single token.

There must be **no space** between a keyword and its `(` — write `enum(...)`,
`default(...)`, `validate(...)`, never `enum (...)`.

### Types

The base types, from `gen/parser`'s `baseTypes` set plus the two parametric forms:

| Type | Notes |
|---|---|
| `uuid` | |
| `text` | |
| `int` | |
| `decimal` | |
| `bool` | |
| `date` | calendar date, no time-of-day, no zone (ISO `YYYY-MM-DD`) |
| `time` | wall-clock time-of-day, no date, no zone (ISO `HH:MM:SS`) |
| `timestamptz` | instant on the timeline, with zone |
| `jsonb` | arbitrary JSON value |
| `ltree` | hierarchical path |
| `enum(a, b, c)` | inline value list; each value an identifier, all distinct |
| `vector(N)` | embedding of dimension `N` (a positive integer) |

Each type's GraphQL mapping — and the distinction between `enum` (a per-table enum
type) and the scalars — is detailed in [Types & scalars](types-and-scalars.md).

### Modifiers

Modifiers follow the type token, in any order:

| Token | Meaning |
|---|---|
| `?` | nullable |
| `pk` | primary key (exactly one per table) |
| `unique` | single-column unique constraint |
| `default(X)` | default value; `X` is stored verbatim and emitted into the column DDL |
| `check(X)` | check constraint; `X` is stored verbatim |
| `->Table.field` | foreign key; see [Relations & hierarchies](relations-and-hierarchies.md) |
| `inverse(<name>)` | declared inverse list field on the referenced table; requires `->Table.field`, may not sit on a `hidden` column; see [Relations & hierarchies](relations-and-hierarchies.md) |
| `filter` | exposed as a GraphQL filter argument |
| `sort` | exposed as a GraphQL `orderBy` target |
| `searchable` | full-text index; opts the column into `_search` tsquery semantics (text columns only) |
| `abac` | valid target in permission conditions; see [Permissions & scoping](permissions-and-scoping.md) |
| `hidden` | excluded from all GraphQL output and from create/update inputs |
| `validate(...)` | field validation rules; see below and [Directives](directives.md) |
| `time` | marks the timestamptz time anchor of a `series` block (series only) |
| `hierarchical` | marks an `ltree` column as a tag-path column with `_descendant_of` / `_ancestor_of` / `_match` filters (ltree only) |

`default(X)` and `check(X)` pass their inner text straight through to the database —
omni does not interpret them. `default(gen_random_uuid())`, `default(now())`,
`default('human')`, and `check(effect in ('allow','deny'))` are all literal Postgres
fragments.

Postgres rewrites both on store, so a migration plan compares them with what it
reads back rather than character for character. A check ignores case, spacing,
and the parentheses Postgres adds around the operands of `and`, `or` and `not`:
`check(a is not null or b is not null)` matches the stored
`((a IS NOT NULL) OR (b IS NOT NULL))`. Grouping the author needs must still be
written — `(a or b) and c` and `a or (b and c)` stay different checks. A numeric
default is compared by value: `default(-1)` matches the stored `'-1'::integer`.

### Field validation

`validate(...)` attaches one or more named validation rules to a field. The rules
run as a built-in `before_create` / `before_update` hook — the engine collects
every failure across every field and returns them together, so a client can show
all errors at once (`internal/engine/builtin_hooks.go`, `registerValidation`).

The body is a comma-separated list; each entry is `name` (no args) or `name=arg` /
`name=arg1 arg2 ...` (space-separated args after the `=`):

```
email     text  validate(required, email)
age       int   validate(gte=0, lte=120)
status    text  validate(oneof=draft submitted approved)
```

The rule-name vocabulary is closed — the parser rejects an unknown rule name so the
engine never silently skips one. The full list (string, numeric, date/time, and
cross-field rules) is in [Directives](directives.md#fieldvalidate--validation-rules).

## Directives

A directive occupies its own line inside a block and begins with `@`. Table-level
directives:

| Directive | Meaning |
|---|---|
| `@timestamps` | the parser adds `created_at` / `updated_at` (both `timestamptz default(now())`); every update moves `updated_at` |
| `@scoped` | rows belong to a group; requires a `group_id` foreign key. Default-deny access control. |
| `@audit` | mutations are written to the audit log |
| `@permissions(read: ROLE, write: ROLE)` | default read/write roles; both required |
| `@unique(col_a, col_b, ...)` | composite unique constraint (two or more columns) |

`series` blocks add `@retain` and `@aggregate`; `file` blocks add `@storage`,
`@maxsize`, and `@mimetypes`. A series-only or file-only directive on the wrong kind
of block is rejected. Every directive, its arguments, and what it generates is
detailed in [Directives](directives.md).

## Rename blocks

```
rename WorkflowStates {
  match ticket_kind labels name changes_requested
  set   name malformed category dropped state_type dropped
  since "1.1"
}
```

A rename block is row history, not shape: a standing fact that rows once known by
the match values are now known by the set values ("X used to be called Y"). The
planner turns each block into one conditional `UPDATE` — `SET` the set pairs
`WHERE` the match pairs ANDed — executed after all DDL in the same apply
transaction, so a widened check constraint accepts the new values. On a database
whose rows already converged the `UPDATE` matches zero rows: a no-op. There is no
sequencing — directives are evaluated against actual rows, never walked as a
version chain, so skipping releases (1.0 → 1.3) just works.

The same block also carries column history:

```
rename Tickets {
  column reporter_id owner_user_id
  since "2.0"
}
```

A `column <old> <new>` line declares that a column of the block's table was
once called `old` and is now called `new`. Several `column` lines may appear
in one block. A block may hold `column` lines, a `table` line, `match`/`set`
pairs, or any combination of them; `since` applies to all of them. The planner runs the column renames as a
pre-pass between introspection and diff: for each line whose physical table
still has `old` and lacks `new` it emits `ALTER TABLE t RENAME COLUMN old TO
new` first in the plan, before every diff op, and rewrites the introspected
shape so the diff sees no drop and no add for that column. A line whose table
lacks `old`, or already has `new`, emits nothing: converged. Ticket kinds
resolve to their `_data` extension tables exactly as row renames do.

The same block also carries table history — a table renamed in place:

```
rename Epics {
  table DevPlans
  column level stage
  since "2.0"
}
```

A `table <OldName>` line declares that the block's table was once called
`OldName` and is now called by the block's name; the planner renames the
physical table in place rather than dropping and recreating it. Table
renames run as a pre-pass before everything else: `RENAME TABLE` moves the
table (ticket kinds to their `_data` extension table, as always), the old
kind's read view is dropped so the dead kind name stops serving the same
data, and the constraints, indexes, and foreign keys whose names embed the
old table name are renamed to their desired names — a pure table rename
plans as non-destructive renames, never a drop plus an add. A self-referencing
foreign key (or one pointing at another table renamed in the same plan) is
carried along: the planner rewrites the introspected reference before pairing
constraints, so the key renames instead of diffing as a destructive drop and
add.

A table rename is also an identity rename. Wherever core stores the kind's
name, the planner emits a conditional `UPDATE` after all DDL, in the same
transaction: `tickets.kind`, `workflowstates.ticket_kind`, and
`rolepermissions.resource` move from the old kind name to the new, and the
free text saved views (`name`, `title`, `source`) and board layouts (`layout`)
store gets the kind name and its GraphQL field replaced — every row keeps its
id. A rename whose workflow states exist under both the old and the new kind
name is refused before anything changes: the identity `UPDATE` would collide
on `WorkflowStates`' unique `(ticket_kind, name)`. If the old table is already
gone the rename emits nothing — converged; if both the old table and the
rename target exist, or the old name is ambiguous between the `_data`
extension table and the bare name, the plan stops naming the relations
instead of guessing.

Rules:

- `match` lists `column value` pairs (one or more lines accumulate, all ANDed).
  A block with no `column` lines must have a non-empty `match`: an unguarded
  `UPDATE` would rewrite the whole table. A block that already carries
  `column` lines may omit both `match` and `set`, but a `match` without a
  `set` (or the reverse) is still an error.
- `set` lists `column value` pairs the same way. A block with no `column`
  lines must have a non-empty `set` and must not touch the primary key —
  changing a row's identity is delete+insert, not a rename, and the foreign
  keys pointing at it would break.
- `column` names a column rename: `new` must be a field of the desired table;
  `old` must not be; `old` and `new` must differ; the renamed column must not
  be the primary key; no two `column` lines in a block may share an `old` or
  a `new`.
- `table` names a table rename and takes exactly one identifier — the old
  table's DSL name. At most one `table` line per block; `old` and the block's
  name must differ; `old` must not be a table the schema still declares (a
  table renamed away disappears); and no two table renames may share an old
  name or rename to the same new name.
- Values are bare identifiers or `"quoted strings"` (for spaces, dots, quotes).
  They are emitted as SQL string literals, which Postgres coerces to the column's
  type. Write the DSL table name (`rename Bugs`, not `rename bugs_data`); the
  planner resolves ticket kinds to their physical extension tables.
- `since` is optional and takes exactly one value — the release that introduced
  the rename, for the prune policy. Entries accumulate one per rename event
  (adds, drops, and column changes need none) and can drop once upgrades from
  before their `since` are no longer supported.
- A rename block lives with the fragment that owns the rows (usually the
  plugin's fragment, e.g. `mci.dsl`), not necessarily the fragment that owns the
  table. Renames for one table should live in a single fragment — fragment
  routing keys ownership by kind+name, so two fragments renaming the same table
  would collide.

Postgres carries constraints and indexes along with a renamed column, so the
data survives the `RENAME COLUMN`. The planner renames the introspected
index, foreign-key, and check names that embed the old column name to their
desired names, so a pure column rename plans as exactly one non-destructive
op; without the directive the same schema change plans as a destructive
drop plus an add.

The op stays standing, and `migration.Plan` counts its `CountSQL` in plan
order before deciding what to show: a rename that would change zero rows
is left out of the plan entirely, so a converged schema with a rename block
plans as `NoOp` (zero steps) on every surface that renders `migration.Plan`,
and a fully converged second apply of the same DSL changes nothing. A kept
rename carries its counted rows in its description, as `… (N rows)`; a rename
whose count could not be read stays visible with no suffix — a missing count
is not evidence the rows converged. The op is never classified destructive:
the reviewed directive is the authorization, and the statement is
conditional.

A rename block only SETs literals, so a column swap (e.g. `blocked_by` A→B
becomes `blocks` B→A) cannot be expressed as a rename — it needs a boot-time SQL
fixup (see `cmd/omni/linkcanon.go`, pattern `emailnormalize.go`).

## Channel blocks

```
channel chat.* "One ephemeral channel per chat room" {
  access granted
}
```

A channel block configures an ephemeral pub/sub channel: a name the `publish`
mutation sends on and `events(types: [...])` listens to, with no table and no rows
behind it (see [Subscriptions & events](subscriptions-and-events.md#ephemeral-pubsub-publish-without-a-row)).
The block is the whole configuration of who may use the channel — **a channel no
block declares is refused on both ends**, so declaring one is deliberate.

The name is dot-separated identifier segments, lower-cased by the parser. A name
ending in `.*` configures a whole family by prefix: `chat.*` covers `chat.room42`
and `chat.lobby` (but not `chatter.x`). An exact name wins over a pattern that
also matches, and a longer pattern wins over a shorter one. A bare `*` is
rejected — "every channel" is the absence of configuration, not a configuration.

The one line a block may carry is `access`, with one of three modes
(`ir.ChannelAccess`); omitted, it is `granted`:

| Mode | Publish | Subscribe |
|---|---|---|
| `open` | any authenticated caller | any authenticated caller |
| `granted` | a `write` grant on `channel:<name>` | a `subscribe` grant on `channel:<name>` |
| `scoped` | the `write` grant, **and** a `groupID` the publisher belongs to | the `subscribe` grant; each event reaches only subscribers who can see its group |

The permission resource is `channel:` plus the declared name, pattern included —
one grant on `channel:chat.*` covers every room. A plugin declares its channels in
its schema fragment, and approving the fragment grants the plugin `write` and
`subscribe` on each of them, exactly as it grants the four table actions on the
fragment's tables. Anonymous sockets are refused in every mode.

Addressing needs no new block syntax: a channel block declares who may
use the channel, and each `publish` decides who an event is for.
Addressed publish (`recipientID` on the `publish` mutation, an optional
`ID` naming one user) is authorized exactly like an unaddressed publish
on the same channel — the access line above is the whole gate — and
delivery additionally narrows to the named recipient's subscriptions.
The recipient is trimmed and stamped server-side into the event's
`owner_id`; an empty or absent `recipientID` publishes unaddressed.
Delivery mirrors the `@personal` table-row check: an addressed event
reaches only its owner's live subscriptions (a non-owner's subscription
never receives it), while an event without a recipient behaves exactly
as before. Addressing composes with every mode: `open` and `granted`
channels narrow by recipient alone, and a `scoped` channel still needs
the publisher's `groupID` and still confines each event to subscribers
who can see its group. See [Subscriptions &
events](subscriptions-and-events.md#addressed-publish-per-user-delivery)
for who may address and the fire-and-forget limits.

## Validation

`Parse` rejects a schema — reporting `file:line: message` — when, among others:

- a `->Table.field` names a table or field that does not exist;
- a foreign key's base type differs from its target's base type;
- an `inverse(<name>)` sits on a column with no `->Table.field`, on a `hidden` column, names a non-lower-camel identifier, or collides on the target type with a column field, a forward relation field or another inverse name (including one from another fragment);
- a table does not have exactly one `pk` field;
- a field name repeats within a table, or an enum value repeats within a field;
- a table name is reserved or is not a valid identifier;
- a `@scoped` table has no `group_id` foreign key;
- an `@unique(...)` names a column the table doesn't have, or lists fewer than two
  columns (use the field-level `unique` modifier for one column);
- `searchable` is used on a non-text column, `hierarchical` on a non-ltree column,
  or `time` on anything but a series timestamptz field;
- a `validate(...)` names an unknown rule;
- a rename block carries neither a `column` line, a `table` line, nor a
  `match`+`set` pair, or carries a `match` without a `set` (or the reverse);
  matches or sets an unknown column; sets the primary key; carries a `column`
  line whose `new` is not a field, whose `old` is still a field, whose `old`
  and `new` are the same, that touches the primary key, or that shares an
  `old` or a `new` with another `column` line; carries a `table` line that
  renames the table to itself, that names a table the schema still declares,
  that takes anything but one identifier, or more than one `table` line, or
  shares an old name or a new name with another table rename; carries two
  `since` lines; or names a table that does not exist;
- a channel block's name has a `*` anywhere but as its last segment (or is a bare
  `*`), a segment that is not an identifier, or repeats an earlier channel's
  name; or the block carries a line other than one `access open|granted|scoped`,
  or a directive;
- a type, modifier token, or directive is unrecognized, or a line is malformed.

A failed parse returns the zero schema and the error — nothing partial is applied.

## Grammar summary

```
file       = { line } .
line       = blank | comment | block .
block      = ("table" | "series" | "file" | "ticket") ident "{"
             { blank | comment | field | directive } "}" .
            | "rename" ident "{"
              { blank | comment | renameLine } "}" .
            | "channel" channelName [ string ] "{"
              { blank | comment | accessLine } "}" .
renameLine = ("match" | "set") { column value } | "column" ident ident
           | "table" ident | "since" value .
channelName = ident { "." ident } [ ".*" ] .
accessLine = "access" ( "open" | "granted" | "scoped" ) .
column     = ident .
value      = ident | string .
field      = ident type { modifier } [ string ] .
type       = baseType | "enum(" identList ")" | "vector(" int ")" .
 modifier   = "?" | "pk" | "unique" | "filter" | "sort" | "searchable"
            | "abac" | "hidden" | "time" | "hierarchical"
            | "default(" text ")" | "check(" text ")"
            | "validate(" ruleList ")" | "->" ident "." ident
            | "inverse(" ident ")" .
directive  = "@timestamps" | "@scoped" | "@audit"
           | "@permissions(" "read:" ident "," "write:" ident ")"
           | "@unique(" identList ")"
           | "@retain(" interval ")"            (* series only *)
           | "@aggregate(" aggArgs ")"          (* series only *)
           | "@storage(" adapter [ "," kvList ] ")"   (* file only *)
           | "@maxsize(" size ")"               (* file only *)
           | "@mimetypes(" mimeList ")" .       (* file only *)
```

## Worked example

A pair of tables straight from `schema/core-auth.dsl` — a billing plan referenced by
the users that belong to it:

```
table Plans {
  id                       uuid  pk  default(gen_random_uuid())
  name                     text      unique  filter
  max_storage_bytes        int       default(-1)   "Maximum storage in bytes; negative = unlimited, 0 = deny-all"
  max_ai_spend_cents_month int       default(-1)   "Monthly AI spend cap in USD cents; negative = unlimited, 0 = deny-all"

  @timestamps
}

table Users {
  id          uuid     pk  default(gen_random_uuid())
  email       text         unique filter                "Login email"
  name        text     ?   filter                       "Display name"
  password    text     ?   hidden                       "Bcrypt hash, never in GraphQL output"
  kind        enum(human, plugin)  default('human')      "account kind"
  plan_id     uuid     ?   ->Plans.id                  "Billing plan; null = no plan (unlimited)"
  billing_group_id uuid ?  ->Groups.id                 "Billing group; null = derive (single direct membership) or unlimited"
  created_at  timestamptz  default(now()) sort
}
```

The billing root is completed by `Groups.plan_id` (nullable → unlimited)
and by `group_id` on the usage tables (`StorageDelta`, `AiCalls`),
stamped at write time — see [Quotas & rate limits](quotas-and-rate-limits.md).
Pre-Plan-179 rows used `0 = unlimited`; they converge to `-1` via the
`migrateQuotaSentinel` boot fixup, since `0` now means deny-all.

From these two blocks omni generates, for each table: the GraphQL object type, a
`plans` / `users` list query (with `filter`, `orderBy`, `limit`, `offset`), a
`plansByID` / `usersByID` single-row query, aggregate and groupedBy queries,
`createPlans` / `updatePlans` / `deletePlans` (and the `Users` equivalents) plus
bulk create, and — because `Users.plan_id` is a foreign key — a `plan` relation
field on the `Users` object that resolves the referenced `Plans` row.

Note the modifiers doing work here: `unique filter` on `email` and `name` (unique
constraint plus a filter argument), `hidden` on `password` (never in output, never
in inputs), an inline `enum(human, plugin)` with a Postgres-literal `default('human')`,
a nullable foreign key (`plan_id uuid ? ->Plans.id`), and `@timestamps` on `Plans`
auto-adding `created_at` / `updated_at`.

## See also

- [Types & scalars](types-and-scalars.md) — every base type and its GraphQL mapping.
- [Relations & hierarchies](relations-and-hierarchies.md) — foreign keys and ltree
  hierarchies.
- [Directives](directives.md) — every directive's arguments and effects.
- [Queries & filtering](queries-and-filtering.md) and [Mutations](mutations.md) —
  what the DSL generates.
