# Relations & hierarchies

Two kinds of structure connect rows: **foreign keys** (one table referencing
another) and **hierarchies** (a table referencing itself to form a tree). omni
generates relation fields for the first and — under a specific table shape —
auto-manages a materialized path for the second. Both are exemplars of the server
staying dumb: a relation field appears because a column is a foreign key, and a tree
gets a managed path because the table has the right *shape*, never because the
engine knows what the table means.

## Foreign keys

A foreign key is the `->Table.field` modifier on a column:

```
table Users {
  id       uuid  pk  default(gen_random_uuid())
  plan_id  uuid  ?   ->Plans.id   "Billing plan; null = no plan"
}
```

The parser records the reference (`gen/ir/types.go`, `Reference`) and validates it
against the fully parsed schema (`gen/parser/validate.go`, `validateRefs`): the
target table and field must exist, and the referencing column's base type must equal
the target's base type. A dangling reference or a type mismatch fails the parse with
a `file:line:` error.

### The generated relation field

For every foreign-key column, the engine adds a **relation field** to the GraphQL
object type alongside the scalar column (`engine/schema.go`, `objectFields` and
`fkOutField`). The field name drops a trailing `_id` from the column
(`relationFieldName`):

| FK column | scalar field | relation field | relation type |
|---|---|---|---|
| `plan_id` | `planId` | `plan` | `Plans` |
| `group_id` | `groupId` | `group` | `Groups` |
| `parent_id` | `parentId` | `parent` | (self) |

If the column doesn't end in `_id`, the relation field gets `Related` appended so it
can't collide with the scalar (`role` column → `roleRelated`). So a query can select
both the raw key and the joined row:

```graphql
query {
  users {
    id
    planId          # the uuid column
    plan { name }   # the resolved Plans row
  }
}
```

A null foreign key resolves the relation to `null`; a non-null FK pointing at a
missing row also resolves to `null` (a dangling reference is not an error at read
time).

### Inverse relations are opt-in through `inverse(<name>)`

Declare the inverse direction on the foreign-key column with
`inverse(<name>)`:

```
table Users {
  id      uuid pk
  plan_id uuid ? ->Plans.id inverse(users)
}
```

For every foreign key with the modifier the engine adds a list field
named `<name>` on the target type (`Plans.users: [Users!]!`), plus on
every typed ticket kind when the key references `Tickets.id` (a kind's
row carries the anchor's id). A self-reference
(`parent_id ->Tickets.id inverse(children)`) works the same way.
Nothing is generated for a foreign key without the modifier: implicit
reverse traversal stays omitted to avoid reverse-traversal blowups.

The field takes `filter` (the child's filter input), `orderBy` (the
child's order clauses) and `limit` (Int, rows **per parent**). Omitted
`limit` returns every matching child, as a top-level list does. A
parent with no children gets an empty list, never null.

Batching is one SQL statement per selected relation per nesting level:
when a list query runs, the engine collects the distinct referenced
values across all parents, issues one child `List` with
`fk IN (...)` (partitioned by the foreign key when `limit` is given),
and groups the rows back onto their parents — forward and inverse
alike, at any depth. The child rows go through the child table's
ordinary list path, so scoping and hooks apply unchanged.

A query may nest inverse list fields at most 3 levels deep (forward
fields do not count). Deeper nesting is refused before any SQL runs.
Parent filtering by children and nested aggregates are out of scope.


### Prefetch and N+1 avoidance

A naive relation resolver would issue one `GetByID` per parent row — the classic
N+1. omni avoids it with `prefetchRelations` (`engine/schema.go`): when a list query
runs, the engine inspects the selection set, finds which relation fields the caller
actually selected (walking inline and named fragments), collects the distinct FK
values across all parent rows, and issues **one** `LookupByIDs` per selected
relation. The fetched rows are stashed on each parent at the key `__rel_<relName>`,
and the per-row `fkOutField` resolver reads from there with no further database
trip.

On a selection-set miss the per-row resolver falls back to `GetByID` — the result is
correct either way — but the test suite asserts the round-trip count to guard
against silent N+1 regressions. Plugin authors writing heavy list queries can rely
on selected relations being batched.

## Hierarchical tables

A table that references itself forms a tree. omni supports trees with a Postgres
`ltree` materialized path: a string of dot-separated labels recording a row's
ancestry, so "everything under node X" is a single indexed query instead of a
recursive walk.

### The triggering shape

The behavior is **structural** — it triggers on the shape of the table, not its
name. `RegisterBuiltinHooks` (`internal/engine/builtin_hooks.go`) installs the
ltree auto-compute hook for a table when **both** hold:

- `hasSelfReferencingParent` — the table has a `parent_id` column whose foreign key
  points back at the **same** table. (A `parent_id` pointing at a *different* table
  is a different relationship and does not trigger this.)
- `hasLtreePath` — the table has a column named exactly `path` of type `ltree`.

Both column names are fixed by convention: an arbitrary `breadcrumbs ltree` or a
`parent_id` to another table stays out of scope. This is the canonical "stays dumb"
example from the [Philosophy](philosophy.md): *every* table with a self-referencing
`parent_id` and a `path ltree` gets a materialized path — never "the Folders table
gets X." `Folders` in `schema/schema.dsl` is just an instance of the shape:

```
table Folders {
  id        uuid   pk  default(gen_random_uuid())
  group_id  uuid       ->Groups.id     "Scopes the folder tree to one group"
  parent_id uuid   ?   ->Folders.id    "Null = root folder; auto-manages path"
  name      text       filter
  path      ltree      unique  sort    "Auto-managed materialized path, do not set manually"

  @timestamps
}
```

### The path is server-computed, not a client input

This is the important part for callers. The `path` column is **never** a
client-supplied input. The engine excludes it from create and update inputs
(`isAutoManagedLtreePath` in `engine/builtin_hooks.go`, consumed by `inputFields` in
`schema.go`): a required `path: Ltree!` input would force every caller to send a
value the hook then overrides — and let a wrong or empty value slip through on any
path the hook missed. The predicate mirrors the hook-registration condition exactly,
so the input shape and the auto-compute never drift.

What the create hook actually does (`registerLtreeAutoCompute`):

1. Generate the new row's `id` up front (overriding the Postgres
   `default(gen_random_uuid())`) so the path can be built from it.
2. If `parent_id` is set, look up the parent row's `path`.
3. Compute `path = ltree.Child(parentPath, newID)` — the parent's path with the new
   id appended as a label (a root with no parent gets a single-label path). UUID
   hyphens become underscores, since ltree labels allow only `[A-Za-z0-9_]`.
4. Fail loudly if the computed path is empty rather than letting a NULL reach the
   NOT NULL column.

So a client just sets `parentId` (or omits it for a root) and the server fills in
`path`. Reparenting is supported: one UPDATE rewrites the moved row's path and
every descendant's path atomically (`engine.SubtreeMover`), with a cycle check
(rejected when the new parent is the row itself or a descendant) and a scoped
parent rule (creating or moving under a parent requires the caller can read the
parent, else rejected as not-found). Descendants' `updated_at` is deliberately
untouched.

### Querying the hierarchy: ltree filters

Every `ltree` column exposes hierarchical filter operators on top of the standard
ones (`engine/schema.go`, `filterFields` and `scalarFilterFields`). Two surface as
top-level shortcut arguments next to the column filter, and three as operators
inside the column's filter input:

| Filter | Postgres op | Meaning |
|---|---|---|
| `<col>DescendantOf: String` | `<@` | rows whose path is at or below the given path |
| `<col>AncestorOf: String` | `@>` | rows whose path is at or above the given path |
| `<col>: { _descendant_of }` | `<@` | same, as a column operator |
| `<col>: { _ancestor_of }` | `@>` | same, as a column operator |
| `<col>: { _match }` | `~` | match an lquery pattern, e.g. `"campaign.*.product.*"` |

All three translate to GIST-indexed operators. Fetching a folder subtree is one
filtered list query:

```graphql
query {
  folders(filter: { pathDescendantOf: "root_org1.team_a" }) {
    id
    name
    path
  }
}
```

The `DescendantOf` / `AncestorOf` shortcuts flow through a separate `PathFilters`
slice in the engine's list options, while the `_descendant_of` / `_ancestor_of` /
`_match` operators flow through the normal predicate tree — both end up as the same
GIST-indexed SQL.

> Note: the `hierarchical` field modifier also enables these ltree filter operators
> and a GIST index on a tag-path `ltree` column. The auto-managed `path` described
> above is a separate, name-and-shape-triggered behavior — a column can be a
> `hierarchical` tag path without being the self-referencing materialized `path`.

## See also

- [Schema DSL](schema-dsl.md) — the `->Table.field` modifier and ltree type.
- [Types & scalars](types-and-scalars.md) — the `Ltree` scalar.
- [Hooks & lifecycle](hooks-and-lifecycle.md) — the built-in hooks, including ltree
  auto-compute.
- [Queries & filtering](queries-and-filtering.md) — the full filter operator set.
