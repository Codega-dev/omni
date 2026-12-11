# Codegen server expansion plan

## Context

The codegen server today is the runtime IR-driven engine described in
[../design.md](../design.md). Its current GraphQL surface covers basic CRUD
(`list`, `get`, `create`, `update`, `delete`), a small filter input
(equality only, plus the new `pathDescendantOf` / `pathAncestorOf` for
ltree), orderBy + limit/offset pagination, and per-table subscriptions.

The visual designer (garnish) is now generating real ticketing pages
against this surface and immediately hits the gaps: no aggregations means
no dashboards, no joins means raw UUIDs in every list, no rich filters
means client-side filtering of all data the user has access to, no
validation runtime means inputs only fail at the SQL boundary with ugly
errors. This plan closes those gaps.

The server work runs in parallel with two other workstreams (client-side
Op-as-type + binding model, and plugin SDK). Both consume the surfaces
this plan ships but are not on its critical path — only the validation
IR and the engine hooks have interface contracts the other workstreams
depend on.

## Confirmed decisions

These were settled during design discussion; they are inputs to the
plan, not open questions.

1. **No expression language in the DSL or anywhere in the engine.**
   Validation rules are a closed enum of named rule kinds; row-level
   access control uses Go hooks; computed defaults use Go hooks; no
   parsed-and-evaluated string predicates anywhere.
2. **Validation vocabulary mirrors `go-playground/validator`** — the
   rule names and semantics, not its reflection-based dispatch.
3. **Joined data is server-side, single-hop initially, batched via
   pre-fetch in the parent list resolver.** Every FK column exposes
   both the scalar id field and a nested object selection in GraphQL.
   The parent list resolver inspects the GraphQL selection set,
   collects FK values across all rows, and issues one `WHERE id IN
   (...)` per selected relation per page via a new
   `DataSource.LookupByIDs` primitive. Per-row relation resolvers
   read from a request-local map populated by the pre-fetch. This is
   performance-equivalent to DataLoader for typical CRUD pages (1-2
   queries instead of N+1) and trivially swappable to DataLoader when
   cross-resolver dedup becomes a measured concern — the `LookupByIDs`
   primitive is the swap point.
4. **Aggregations follow the Hasura pattern.** Per-table
   `<table>Aggregate { aggregate { count, sum { col } ... } }` and
   `<table>GroupedBy(by: [...]) { key { col }, aggregate {...} }`.
5. **Row-level access: hybrid.** Default-deny on `@scoped` tables means
   a row's `group_id` must match a group the user is a member of, or
   the row is invisible. Anything beyond that is a Go hook. No `@policy`
   directive — it would require an expression language.
6. **Subscription filtering: event-level only.** The same `FilterInput`
   used by list queries can be passed to subscriptions; the engine
   evaluates it against event fields (group_id, resource_type, event_type)
   before broadcasting. Row-content filtering is out of scope for v1.
7. **ltree paths auto-compute from `parent_id`.** Eliminates the
   two-step create dance in garnish pages and removes the
   `transform: ltreeChild` escape hatch from binding specs.
8. **Compound unique constraints.** Small parser extension; needed by
   `TicketTemplateFields(template_id, field_name)` and likely others.

## Architecture sketch

The engine grows two cross-cutting subsystems:

**Hooks** (`internal/engine/hooks.go`, new) — a registry keyed by
`(operation, table)`. Operations are `before_list`, `before_read`,
`before_create`, `before_update`, `before_delete`, `after_read`,
`after_create`, `after_update`, `after_delete`. Each hook is a Go
function with a typed signature appropriate to its phase. Hooks
registered at startup. The engine invokes them at the marked points
in the resolver path. Multiple hooks per (op, table) compose; first
non-nil error short-circuits.

**Validation** (`internal/engine/validate/`, new) — a package containing
one Go function per rule kind (`required`, `email`, `min`, `max`, `len`,
`oneof`, ...). The parser stores per-field `[]ValidateRule{Kind string,
Args []string}` in the IR. The engine evaluates rules from IR before
forwarding to the DataSource by hooking into `before_create` /
`before_update`. Failures return a structured `ValidationError` that
the GraphQL layer translates into a typed error response.

The hooks subsystem is built first because almost everything else uses
it as scaffolding (RLS, computed defaults, validation, scoping).

## Milestones

Each milestone is independently shippable and testable.

### M1 — Hooks framework

Foundational. Nothing else in this plan moves cleanly without it.

- `internal/engine/hooks.go`: registry, signatures per phase, fan-out.
- Wire invocation points into `schema.go` resolvers (`b.listField`,
  `b.byIDField`, `b.createField`, `b.updateField`, `b.deleteField`).
- The existing `b.callHook(ctx, "list", t.Name, p.Args)` becomes the
  `before_list` invocation; rename for consistency.
- Public API surface in `codegen/server/hooks.go`: `BeforeList`,
  `BeforeRead`, `BeforeCreate`, `BeforeUpdate`, `BeforeDelete`,
  plus `After*` symmetric set.
- Tests: register a hook, verify it fires; verify ordering of multiple
  hooks; verify error short-circuits.

**Scope cost**: 1-2 days. Mechanical.
**Risk**: low.

### M2 — DSL `validate(...)` modifier + IR + engine runtime

- Parser: extend `gen/parser/parser.go` `parseField` to recognize
  `validate(rule, rule, rule)` alongside the existing `check(...)`
  modifier. Each rule is `name` or `name=args`.
- IR: add `Validators []ValidateRule` to `ir.FieldDef`.
- New package `internal/engine/validate/`: one Go function per rule.
  Starter set (closed enum): `required`, `required_if`, `required_with`,
  `email`, `url`, `uuid`, `alpha`, `alphanum`, `numeric`, `gt`, `gte`,
  `lt`, `lte`, `min`, `max`, `len`, `oneof`, `regexp`, `contains`,
  `startswith`, `endswith`, `eqfield`, `nefield`, `gtfield`, `ltfield`,
  `before`, `after`, `mindate`, `maxdate`, `disablepast`,
  `disablefuture`, `beforefield`, `afterfield`.
- Engine integration: a built-in `before_create` and `before_update`
  hook runs the validators per field before any user hook fires.
- GraphQL error shape: `ValidationError { field, rule, message }`.
- Tests: per rule, per-field. Round-trip: DSL → IR → eval.

**Scope cost**: 3-4 days.
**Risk**: medium (rule semantics need to match `go-playground/validator`
exactly so client codegen can mirror them).

### M3 — Auto-compute ltree path from `parent_id`

- Detect tables with both `path ltree` and `parent_id uuid` (any FK to
  itself).
- Built-in `before_create` hook: when `parent_id` is set, look up the
  parent's `path`, compute the child path via the existing
  `codegen/ltree.Child(parentPath, newID)`, set it on the input.
- Built-in `before_update` hook: if `parent_id` changes, recompute
  `path` for this row AND all descendants (transactional).
- Tests: create root, create child, create grandchild, reparent.

**Scope cost**: 1-2 days.
**Risk**: medium — reparenting with descendants is the tricky part.
Can defer reparenting to a later milestone if needed (v1: parent_id
is immutable post-create).

### M4 — Compound unique constraints

- Parser: extend table directives with `@unique(col_a, col_b, ...)`.
- IR: `TableDirectives.CompositeUniques [][]string`.
- Atlas HCL emitter: emit composite UNIQUE constraints.
- Engine: on insert/update conflict, return a typed
  `UniqueViolation { columns }` error.
- Tests: parse, emit, conflict path.

**Scope cost**: 1 day.
**Risk**: low.

### M5 — Aggregations

Hasura-pattern.

- For each table, emit two new GraphQL query fields:
  - `<table>Aggregate(filter): { aggregate: { count, sum, avg, min, max } }`
    where `sum/avg/min/max` are objects with one nullable field per
    numeric column.
  - `<table>GroupedBy(by: [Field!]!, filter): [{ key: { ... },
    aggregate: { ... } }]`
- Resolver translates to SQL: simple aggregate is `SELECT COUNT(*),
  SUM(col), ... FROM t WHERE ...`. GroupedBy adds `GROUP BY`.
- DataSource interface gets two new methods: `Aggregate(ctx, table,
  filter)` and `GroupBy(ctx, table, by, filter)`.
- Engine sql.go: `BuildAggregate` and `BuildGroupBy`.
- Tests: SQL correctness, GraphQL surface, group-by ordering.

**Scope cost**: 3-5 days.
**Risk**: medium. Group-by output shape needs care (typed key per group
column combination).

### M6 — Single-hop FK joins (pre-fetch batched)

Today's baseline is N+1: `fkOutField` at [internal/engine/schema.go:171-194](../../internal/engine/schema.go#L171)
calls `DataSource.GetByID` once per row per selected relation. 50 tickets
with `assignee { name }` selected = 51 queries. M6 replaces that.

- For each FK column on a table, emit a nested object field in the
  GraphQL output type. e.g. `assignee_id uuid ->Users.id` produces
  both `assigneeId: ID` and `assignee: User` in the Ticket type. (This
  half already exists; M6 keeps the surface and changes the resolver.)
- Add `LookupByIDs(ctx, t, cols, ids []any) ([]map[string]any, error)`
  to the `DataSource` interface. Order is not guaranteed; the engine
  reshuffles into a per-id map at the call site. Empty `ids` returns
  empty with no DB round-trip. pgx implementation: `SELECT cols FROM
  t WHERE id = ANY($1)` with a single parameterized array.
- List resolver inspects the GraphQL selection set via graphql-go's
  `ResolveInfo`, identifies which FK relations are selected (walking
  inline + named fragments), collects FK values across all parent rows.
- Issues one `LookupByIDs` per selected relation per page (sequential
  is fine; goroutines per relation is a later optimization).
- Stuffs results into a request-local map keyed by `(table, id)`.
  The map lives in the GraphQL request context — graphql-go's
  `RootObject` is the conventional slot, or attach via `context.Value`.
- Per-row `fkOutField` resolver reads from the request-local map.
  Falls back to `GetByID` only when the map is absent — covers the
  `getByID` single-row query path (no parent list, no pre-fetch).
- The selection-set inspection is the load-bearing piece. If it misses
  a selected relation, the resolver falls back to per-row `GetByID`
  and N+1 returns. The test fixture below catches this.
- Tests: stub `DataSource` records every call. Run a list query with
  one, two, three nested relations selected. Assert: 1 List + N
  LookupByIDs calls (N = relations selected), zero GetByID. Then
  run an existing garnish ticketing page through the upgraded server
  and confirm no behavioral regression.
- Upgrade path (out of scope for M6, documented in code): swap pre-fetch
  with a graphql-go-compatible DataLoader that wraps `LookupByIDs`.
  The `fkOutField` resolver changes one line (read-from-map → call
  loader). No DataSource change, no DSL change, no client change.

**Scope cost**: 5-7 days. The selection-set inspection and
request-local-map plumbing are the day over the naïve estimate.
**Risk**: medium. Real risk is selection-set inspection correctness
(nested fragments, aliases). graphql-go's `ResolveInfo.FieldASTs` and
`ResolveInfo.Fragments` expose what's needed; pattern is well-trodden
across GraphQL servers, but worth a careful test pass.

### M7 — Richer filter predicates

Expand the FilterInput per field beyond equality.

- Per scalar column, emit operator inputs: `_eq`, `_neq`, `_in`,
  `_nin`, `_gt`, `_gte`, `_lt`, `_lte`, `_is_null`. For strings, add
  `_like` and `_ilike`.
- Top-level `_and`, `_or`, `_not` combinators (Hasura-style).
- Engine sql.go: BuildSelect's WHERE clause generator becomes a small
  predicate-tree walker.
- Tests: each operator, combinators, mixed with existing path filters.

**Scope cost**: 3-5 days.
**Risk**: medium-low (well-trodden pattern; main risk is SQL injection
in the operator dispatch — must use parameterized args throughout).

### M8 — Text search

- Per `text` column, add a `_search` operator that maps to Postgres
  `to_tsvector(col) @@ to_tsquery($arg)` for full-text, or to `ILIKE
  '%arg%'` for substring search.
- DSL field modifier: `text searchable` opts into the tsvector path
  (since it requires a GIN index). Without it, only the simpler ILIKE
  is exposed.
- Atlas migration: when `searchable` is set, generate a GIN expression
  index.
- Tests: ILIKE path, tsvector path, index emission.

**Scope cost**: 2-3 days.
**Risk**: low-medium. Tsquery escape-handling can bite — use
`websearch_to_tsquery` for safety.

### M9 — Default-deny `@scoped` enforcement

- Engine ships a built-in `before_list` hook for every `@scoped` table:
  adds `group_id IN (<user's group_ids>)` to the filter automatically.
- Built-in `before_read` hook: rejects if the row's `group_id` isn't
  in the user's groups.
- Built-in `before_create` / `before_update` / `before_delete`:
  rejects if the input's `group_id` (or the existing row's) isn't in
  user's groups.
- User-registered hooks run AFTER the built-in scoping check.
- Test: unauthenticated → blocked, authenticated-in-other-group →
  blocked, authenticated-in-group → allowed.
- Documentation: this changes engine behavior for existing users.
  Document the migration story.

**Scope cost**: 2-3 days.
**Risk**: medium. Backward compatibility — any project that was
relying on no row-level enforcement will start failing reads. Add an
escape hatch (`@scoped(enforce: false)`) for the migration window if
needed.

### M10 — Subscription field filtering

- Each subscription field gains a `filter: <Table>EventFilter`
  argument. Schema:
  ```graphql
  subscription { ticketsEvents(filter: { eventType: ["created"], groupId: "abc" }) { ... } }
  ```
- The event filter input matches a subset of the list FilterInput —
  only fields that exist on the Event payload (`event_type`,
  `resource_type`, `resource_id`, `group_id`, `actor_user_id`).
- Hub-side dispatch evaluates the filter per subscriber before
  delivering. Failed predicates skip the event.
- Tests: subscriber with filter receives only matching events;
  subscriber without filter receives all.

**Scope cost**: 1-2 days.
**Risk**: low.

## Implementation order

The dependencies between milestones suggest this order:

```
M1 (hooks) ──┬─→ M2 (validation)
             ├─→ M3 (ltree auto)
             └─→ M9 (default-deny @scoped)

M4 (compound unique) — independent, any time
M10 (subscription filter) — independent, any time

M7 (predicates) — independent, but a prerequisite for nice M5/M6 UX
M5 (aggregations) — after M7 is preferred (filters compose with aggregates)
M6 (joins) — after M7 (filter joins benefit from richer predicates)
M8 (text search) — after M7 (it's a new predicate kind)
```

Suggested ordering as a single stream:

1. M1 — hooks (foundation)
2. M4 — compound unique (small win)
3. M10 — subscription filtering (small win)
4. M3 — ltree auto-compute (removes the binding-spec wart)
5. M2 — validation (unblocks Plan 2 client-side codegen)
6. M9 — @scoped default-deny (security)
7. M7 — richer predicates (unblocks M5/M6)
8. M5 — aggregations (unblocks dashboards)
9. M6 — joins (unblocks meaningful list views)
10. M8 — text search

Total: roughly 4-6 weeks of focused work at LLM-assisted pace.

## Critical files

Existing files that will be touched:

- [codegen/gen/ir/types.go](../../gen/ir/types.go) — IR additions: `Validators`,
  `CompositeUniques`, `EventFilter` shape.
- [codegen/gen/parser/parser.go](../../gen/parser/parser.go) — parse
  `validate(...)` modifier and `@unique(...)` directive.
- [codegen/gen/parser/validate.go](../../gen/parser/validate.go) — semantic
  validation of the new IR additions.
- [codegen/internal/engine/schema.go](../../internal/engine/schema.go) — new
  GraphQL types: aggregate, grouped-by, nested joins, filter operators,
  event filter; new resolver wiring for hooks.
- [codegen/internal/engine/sql.go](../../internal/engine/sql.go) — predicate-
  tree walker for richer WHERE clauses; aggregation SQL; group-by SQL;
  join helpers.
- [codegen/internal/engine/datasource.go](../../internal/engine/datasource.go)
  — `DataSource` interface gains `Aggregate`, `GroupBy`, `LookupByIDs`
  methods.
- [codegen/internal/engine/pgxsource.go](../../internal/engine/pgxsource.go)
  — pgx-backed implementations of the new DataSource methods.
- [codegen/internal/eventbus/](../../internal/eventbus/) — hub filter dispatch.
- [codegen/ltree/path.go](../../ltree/path.go) — already public, used by M3.

New files:

- `codegen/internal/engine/hooks.go` — hook registry.
- `codegen/internal/engine/validate/` — one file per rule kind plus
  `validate.go` with the dispatcher.
- `codegen/server/hooks.go` — public API for hook registration.
- `codegen/internal/engine/builtin_hooks.go` — the default-deny scoping,
  ltree auto-compute, and validation invocation hooks.

## Verification per milestone

Every milestone gets:
- Unit tests for the new behavior.
- An integration test in `tests/integration/` exercising the new
  GraphQL surface against a live Postgres.
- A pass of `go build ./...` and `go test ./...` at the repo root.

After M5, a smoke test that runs the existing garnish ticketing pages
against the upgraded server to ensure no regressions.

After M9, a manual migration test: take an existing project, enable
default-deny, verify clients with no group membership see nothing.

## Open risks

- **M9 backward compatibility.** Existing projects (if any beyond
  garnish itself) will start failing reads after default-deny lands.
  Mitigation: add `@scoped(enforce: false)` for migration; document
  the change; consider an env-var override during transition.
- **M2 client-server drift.** Validation rules are evaluated twice
  (engine + client codegen). Semantic drift between them is a class
  of bug. Mitigation: a shared fuzz test that runs identical inputs
  through both, asserts identical errors. Run on every CI.
- **M5 performance.** Aggregations on large tables without supporting
  indexes will be slow. Mitigation: document the index patterns;
  consider auto-emitting indexes for FK and `filter`-marked columns
  (most projects want them anyway).
- **M6 pre-fetch correctness.** If the selection-set inspection misses
  a selected relation, the resolver falls back to per-row `GetByID`
  and reintroduces N+1 silently. Mitigation: a stub-DataSource test
  that asserts round-trip counts, not just response correctness. Runs
  every generated list query with each nested relation selected.
- **M3 reparenting cost.** Recomputing descendant paths on parent_id
  change is O(descendants). For deep trees this is expensive.
  Mitigation: defer reparenting to a later milestone; v1 makes
  parent_id immutable post-create.
- **Hook ordering ambiguity.** When multiple hooks register for the
  same phase on the same table, ordering matters. Use registration
  order; document it; consider explicit `Priority int` if needed.

## What this plan deliberately doesn't include

- **DataLoader for join batching.** Single-hop joins work without it.
  Add when measured pages start hitting N+1 problems.
- **Subscription row-content filtering** (only events about rows
  matching X). Requires per-event row-load; significant work; defer.
- **Cross-table policy expressions.** All such cases go through Go
  hooks. Document the pattern with one worked example.
- **Computed defaults via expressions.** Postgres native defaults
  cover the static cases; Go `before_create` hooks cover the dynamic
  ones. No `default(expr)` evaluation.
- **Schema introspection for the designer.** The engine exposes its
  IR via the existing schema endpoint; the designer reads from the
  DSL files it owns. No new introspection surface in this plan.

## How a fresh session picks this up

This document is self-contained. A fresh session should:

1. Read this file end to end.
2. Read [../design.md](../design.md) for context on the runtime IR
   engine, the schema build path, and the GraphQL surface.
3. Read [../dsl-reference.md](../dsl-reference.md) for the DSL grammar.
4. Read [../../gen/parser/parser.go](../../gen/parser/parser.go) and
   [../../internal/engine/schema.go](../../internal/engine/schema.go)
   to ground in current implementation.
5. Pick a milestone, write tests first, implement.
6. Commit each milestone separately with a message referencing this
   plan (`server-expansion M1: hooks framework`).

There are no decisions left to make at the architecture level — the
"Confirmed decisions" section settled them. Choices inside a milestone
(specific SQL formulations, error message wording, exact hook
signatures) are at the implementer's discretion, guided by existing
conventions in the codebase.
