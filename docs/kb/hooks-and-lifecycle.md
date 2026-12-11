# Hooks & lifecycle

Every read, write, and subscription that omni serves passes through a small set
of **hook phases** before (and after) it touches the database. Hooks are the
engine's internal seams — the mechanism by which validation, default-deny
scoping, the permission check, and structural defaults (a computed ltree path, an
auto-filled owner) attach to a request without a single resolver written by hand.

This is the *server stays dumb* principle made concrete: a built-in hook fires
because of a table's **shape**, never its name. "Every hierarchical table gets a
materialized path" is a fair rule; "the Notes table gets X" is not.

## The phases

Hooks fall into two families. **`before_*`** hooks run before the DataSource is
touched and receive a *mutable* payload — they shape the request. **`after_*`**
hooks run after a successful DataSource call and receive the resulting row by
reference; returning an error rejects the completed work before it reaches the
GraphQL layer.

| Phase | Fires | Payload it can shape / inspect |
|---|---|---|
| `before_list` | before a list query runs SQL | `*ListOptions` (e.g. inject `GroupScope`) |
| `before_read` | before a single-row read | the `id` |
| `before_create` | before an insert | the input `map[string]any` |
| `before_update` | before an update | the `id` + input map |
| `before_delete` | before a delete | the `id` |
| `before_subscribe` | before a subscription opens | the table only |
| `after_read` | after a row is read (get-by-id, FK join, **and** each list row) | the row map (mutate to redact, error to drop) |
| `after_create` | after an insert returns | the new row map |
| `after_update` | after an update returns | the updated row map |
| `after_delete` | after a delete | the `id` |

That is the complete set (`internal/engine/hooks.go`). There is no
`after_list` — list rows are gated one at a time through `after_read`.

## When and in what order they run

Each resolver in the generated schema calls the matching `Run*` method at the
right point (`internal/engine/schema.go`, `files.go`). Within one phase the
registry dispatches **wildcard hooks first, then table-specific hooks**, and
preserves registration order inside each group. The first hook to return a
non-nil error short-circuits the chain and the request fails.

That wildcard-first rule matters, because the three built-in registrars target
different scopes. They are installed in this order at engine construction
(`engine.New` → `buildSchema`):

1. **`RegisterBuiltinHooks`** — ltree auto-compute (+ reparent planner), ticket-link
   guard, validation, owner auto-fill. Registered **per table** (table-specific).
2. **`RegisterScopedHooks`** — `@scoped` default-deny enforcement. Registered
   **per table** (table-specific).
3. **`RegisterPermissionHooks`** — the permission-engine check. Registered on the
   **wildcard** table `"*"`.

Because the wildcard slice is dispatched first, the **permission check actually
runs first** within a phase even though it is registered last — coarse "may this
user touch this table at all?" gate ahead of the finer scoping and structural
work. After those, any **caller-supplied hooks** (a pre-populated `cfg.Hooks`
registry) run last, so they see the fully scoped, validated state.

So the effective per-phase order for, say, `before_create` on a `@scoped`
table with an ltree path is:

```
permission check (wildcard)
  → ltree auto-compute / validation / owner auto-fill (built-in, table-specific)
  → scope enforcement (table-specific)
  → caller hooks, if any
  → DataSource insert
  → after_create hooks
```

## The built-in hooks

All of these are installed by `RegisterBuiltinHooks`
(`internal/engine/builtin_hooks.go`), each gated by a **structural predicate** so
it attaches only to tables whose shape calls for it.

### ltree auto-compute

**Trigger:** the table has a `path ltree` column **and** a `parent_id` column
that references the table itself (`hasLtreePath && hasSelfReferencingParent`).
Both halves matter: a `parent_id` pointing at a *different* table, or a
differently-named ltree column like `breadcrumbs`, does not qualify.

On `before_create` the hook generates the new row's `id` up front (overriding the
Postgres `gen_random_uuid()` default, to break the path/id chicken-and-egg),
looks up the parent's `path` (scoped: the caller must read the parent), computes
the child path, and stamps it into the input. It fails loudly rather than letting
an empty path reach a `NOT NULL` column. On `before_update` it plans a reparent
(`planReparent`): when `parent_id` changes, it resolves the new parent, rejects
cycles (under itself or a descendant), stamps the row's new `path`, and stashes
a subtree move the resolver executes inside its transaction (`SubtreeMover`)
before the row UPDATE. Because the path is computed server-side, it is also
excluded from the create/update input shape, so a caller can never supply a value
the hook would override.

Effective per-phase order for `before_update` on a hierarchical table adds the
planner before the scope check, and the resolver runs the rewrite inside
`TxSource.WithTx` when available; a source without `SubtreeMover` keeps the
legacy "not supported" error.

### Validation runtime

**Trigger:** any field on the table carries a `validate(...)` rule
(`tableHasValidators`). The hook runs on both `before_create` and
`before_update`, applies every validator on every field, and **collects all
failures** rather than stopping at the first — clients want to display every bad
field at once. Failures surface as a structured `ValidationError` the GraphQL
layer can route back to specific fields.

### owner_user_id auto-fill

**Trigger:** the table has an `owner_user_id` column that is a foreign key
(`hasOwnerColumn`). The name is fixed by convention — an arbitrary user FK like
`assignee_id` is the caller's responsibility, not the engine's.

On `before_create`, if the input doesn't already carry an `owner_user_id`, the
hook stamps it with the authenticated caller's user ID. An **explicit**
`owner_user_id` is left untouched (an admin tool may assign ownership). The
create input keeps the column but leaves it optional, so a create that omits
it reaches this stamp instead of failing GraphQL validation. This is
the only path by which file-upload rows — whose input has no owner field — get an
accountability owner. A caller with **no user identity** (an unauthenticated
request) hitting a non-nullable owner
column is rejected with a clear message rather than a raw Postgres `NOT NULL`
violation.

### Workflow row validation

**Trigger:** the schema has `WorkflowStates` (`registerWorkflowRowGuards`,
`internal/engine/workflow_rows.go`); a schema without it registers nothing. It
guards `WorkflowStates`, `WorkflowTransitions` and `TicketTemplates` on both
`before_create` and `before_update`, filling a partial update from the stored
row the way the ticket-link guard does. It refuses a transition whose two states
are missing or in different workflows, a guard `workflow.ParseGuard` rejects (a
valid guard is stored in canonical form), a `roles` list `workflow.ValidateRoles`
rejects, an `outcome_routes` value that is neither the id nor the name of a state
in the same workflow, and a template `initial_state_id` that is not one of that
template's states. A transition created without `roles` stores the empty list.
It checks rows only, never ticket state moves; it does not check that a named
role exists and does not require a handler on a computer state. See
[Tickets](tickets.md#transitions).

### Ticket move validation

**Trigger:** the schema has `WorkflowStates`, `WorkflowTransitions` and the
`Tickets` anchor (`registerTicketMoves`, `internal/engine/ticket_moves.go`),
registered from `RegisterBuiltinHooks` beside the default-state stamp, for the
anchor and every flattened ticket kind. On `before_update`, a patch that changes
`state_id` is checked against the five move rules (same workflow, an edge
exists, the edge's `roles` admit the caller, its guard passes, no trap). It runs
after the wildcard permission hook, so `transition` is checked first. On
`before_create` (after the default-state stamp) only rules 1 and 5 apply to the
kind's default state. An allowed move hands the state it checked to the write
resolver through a reserved input key, popped before the write the way a
subtree move is; the anchor `UPDATE` carries `AND state_id = <checked id>`, so a
lost race writes nothing and fails with "moved since it was read". Named roles
are resolved through the `WithRoleHolders` option (`Config.RoleHolders`, one
membership query in `cmd/omni/main.go`); without it no named role is held. Every
decided move files one `TicketLog` transition row. See
[Tickets](tickets.md#transitions).

## Who can register hooks

Be precise here: in the typical path, **callers and plugins do not register Go
hooks at runtime.** The hook registry (`engine.Hooks`) is an *engine-internal*
type. The built-in, scoping, and permission registrars run inside `engine.New`;
the only external seam is `Config.Hooks`, a pre-populated registry the embedder
can pass at construction — used by tests and by the binary's own wiring, not
exposed over the network.

Behavior that a downstream consumer or plugin author wants to add lives
elsewhere by design:

- **Declared in the schema** — `validate(...)` rules, `@scoped`, an
  `owner_user_id` column, a `parent_id`/`path ltree` pair. The structural
  predicates above pick these up automatically.
- **In a plugin** — genuinely custom behavior runs as a separate process over
  reverse-RPC. See [Plugins](plugins.md).

There is no "register my Go callback against the Notes table over HTTP" API, and
there shouldn't be — that would be business logic in the server.

## See also

- [Permissions & scoping](permissions-and-scoping.md) — what the scoping and
  permission hooks enforce, in depth.
- [Auth & identity](auth-and-identity.md) — where the caller's identity (which
  owner auto-fill and scoping read) comes from.
- [Philosophy](philosophy.md) — the *server stays dumb* principle these hooks
  embody.
</content>
</invoke>
