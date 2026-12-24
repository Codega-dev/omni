# Mutations

For every (non-file) table, omni generates four mutations — `create<T>`,
`create<T>Bulk`, `update<T>`, and `delete<T>` — plus the input objects they take.
File tables generate a different upload-oriented set; see
[Files & storage](files-and-storage.md). Everything here is built by
`mutationFields` in `internal/engine/schema.go`.

## The example schema

```
table Users {
  id          uuid     pk  default(gen_random_uuid())
  email       text         unique filter
  name        text     ?   filter
  kind        enum(human, plugin)  default('human')
  plan_id     uuid     ?   ->Plans.id
  created_at  timestamptz  default(now()) sort
}

table Folders {
  id        uuid   pk  default(gen_random_uuid())
  group_id  uuid       ->Groups.id
  parent_id uuid   ?   ->Folders.id
  name      text       filter
  path      ltree      unique sort   "Auto-managed materialized path, do not set manually"
  @timestamps
}
```

`Folders.path` is an **auto-managed ltree** — the engine computes it from
`parent_id`. `Folders` also uses `@timestamps`, which manages `created_at` /
`updated_at`. Both have consequences for the input shapes below.

## The generated mutations

| Mutation | Args | Returns |
|----------|------|---------|
| `create<T>(input: <T>CreateInput!)` | one input object | `T!` — the inserted row |
| `create<T>Bulk(input: [<T>CreateInput!]!)` | a list of inputs | `[T!]!` — the inserted rows |
| `update<T>(id: ID!, input: <T>UpdateInput!)` | id + patch | `T` — updated row, `null` if not found |
| `delete<T>(id: ID!)` | id | `Boolean!` — always `true` on success |

Field names are `create` / `update` / `delete` + the table name verbatim:
`createUsers`, `updateFolders`, `deleteUsers`. (Yes, the table name keeps its
plural — `createUsers` creates one user.)

## Input shapes: what you send

The create and update inputs are **different types** built from the same columns by
`inputFields` in `schema.go`. The rules:

- **Primary key is excluded.** You never send `id` — `default(gen_random_uuid())`
  fills it. (The sole exception is a series time-anchor PK; see
  [Aggregates & series](aggregates-and-series.md).)
- **Hidden columns are excluded.** A `hidden` column (e.g. `Users.password`,
  `Files.storage_key`) never appears in the input or the output.
- **Auto-managed ltree `path` is excluded.** Because the engine derives `path`
  from `parent_id`, exposing it as a required input would force you to send a value
  the hook overwrites — so the generator drops it (`isAutoManagedLtreePath`). Set
  `parent_id` instead and omni materializes the path.
- **Create vs update nullability.** On `<T>CreateInput`, a column that is
  non-nullable **and** has no `default(...)` is wrapped non-null — you must supply
  it — unless the server stamps it on create. `owner_user_id` (when the
  owner auto-fill applies), `group_id` (on a `@scoped` table) and the
  `@personal` column of a table without the broadcast fan-out shape (e.g.
  `SavedTreeFilterDefaults.user_id`; `Notifications.recipient_id` stays
  required) stay in the input but are optional: you may send any of them, and
  the hooks respect an explicit value. On `<T>UpdateInput`, **every** field is optional, so an update is a patch:
  send only the columns you're changing.

So for `Users`, the create input requires `email` (non-null, no default) and
accepts `name`, `kind`, `planId` (nullable or defaulted). `id` and `createdAt`
(defaulted) are omittable; `password` is hidden and absent entirely.

> Tables with only a primary key and no writable columns get a single ignored
> placeholder field `_` so the input type validates — pass `input: {}`.

## Return shapes: what you get back

Create / update / bulk return the table's output type — the full row including
server-filled columns (`id`, defaults, `@timestamps`, and the materialized `path`).
You pick the fields you want, and you can traverse relations in the same response.
`delete<T>` returns `Boolean!`.

## Create

```graphql
mutation {
  createUsers(input: {
    email: "ada@example.com"
    name: "Ada Lovelace"
    kind: human
  }) {
    id
    email
    kind
    createdAt
  }
}
```

```json
{
  "data": {
    "createUsers": {
      "id": "8b1d2c4a-…",
      "email": "ada@example.com",
      "kind": "human",
      "createdAt": "2026-06-20T10:15:00Z"
    }
  }
}
```

`id` and `createdAt` were filled by their defaults; `kind` is the `human` enum
member, stored and returned as `human`.

### Creating a folder — the path is materialized for you

```graphql
mutation {
  createFolders(input: {
    groupId: "1f3e…"
    parentId: "a90c…"
    name: "invoices"
  }) {
    id
    name
    path
  }
}
```

```json
{
  "data": {
    "createFolders": {
      "id": "7d22…",
      "name": "invoices",
      "path": "root.acme.invoices"
    }
  }
}
```

You sent `parentId` and `name`; the engine computed `path` from the parent's path.
You could not have sent `path` — it isn't in `FoldersCreateInput`. `groupId`
may be left out when you belong to exactly one group; the server fills it.

### curl

```sh
curl -s https://omni.example.com/query \
  -H "Authorization: Bearer $OMNI_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "query": "mutation($in: UsersCreateInput!) { createUsers(input: $in) { id email } }",
    "variables": { "in": { "email": "grace@example.com", "name": "Grace Hopper" } }
  }'
```

```json
{"data":{"createUsers":{"id":"f12a…","email":"grace@example.com"}}}
```

### Bulk create

`create<T>Bulk` takes a list and returns the inserted rows in order. v1 loops the
single-row insert and runs the per-row hooks for each (`createBulkField` in
`schema.go`), so a `@scoped` / `@timestamps` table behaves identically to N
individual creates — and the eventbus fires one event per inserted row.

```graphql
mutation {
  createUsersBulk(input: [
    { email: "a@example.com" }
    { email: "b@example.com" }
  ]) {
    id
    email
  }
}
```

```json
{
  "data": {
    "createUsersBulk": [
      { "id": "11…", "email": "a@example.com" },
      { "id": "22…", "email": "b@example.com" }
    ]
  }
}
```

## Update

`update<T>` is a patch keyed by `id`. Every input field is optional; omitted fields
are left untouched. A nil value in the input map is skipped
(`mapFromGraphQLInput`), so you change exactly what you send.

```graphql
mutation {
  updateUsers(id: "8b1d2c4a-…", input: { name: "Ada, Countess of Lovelace" }) {
    id
    name
    email
  }
}
```

```json
{
  "data": {
    "updateUsers": {
      "id": "8b1d2c4a-…",
      "name": "Ada, Countess of Lovelace",
      "email": "ada@example.com"
    }
  }
}
```

If no row with that id is visible to the caller, `update<T>` returns `null` (the
resolver short-circuits when the data source reports no row). On a `@scoped` table,
"not visible to you" and "doesn't exist" look the same from the client — by design.

### curl

```sh
curl -s https://omni.example.com/query \
  -H "Authorization: Bearer $OMNI_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "query": "mutation($id: ID!, $in: UsersUpdateInput!) { updateUsers(id: $id, input: $in) { id kind } }",
    "variables": { "id": "8b1d2c4a-…", "in": { "kind": "plugin" } }
  }'
```

```json
{"data":{"updateUsers":{"id":"8b1d2c4a-…","kind":"plugin"}}}
```

## Moving a ticket

A ticket moves from one workflow state to another with the ordinary update
mutation: `updateTickets` (the shared anchor) or `update<Kind>` (a typed kind such
as `updateBugs`), with a new `stateId`. There is no separate move endpoint or
tool; every client, in any language, gets the same answer from the server.

```graphql
mutation {
  updateBugs(id: "5f0c…", input: { stateId: "9a1e…" }) { id stateId }
}
```

The caller needs the `transition` permission on the ticket's kind (checked
first). Then the server applies five rules; a move that breaks one is refused and
nothing is written:

1. **Same workflow** — the target state belongs to the ticket's template, or to
   its kind when it has no template.
2. **An edge exists** — a workflow transition runs from the current state to the
   target.
3. **The caller is admitted** — the transition's `roles` list is empty, or names
   the caller's account kind (`kind:human` / `kind:plugin`), or names a role the
   caller holds in the ticket's group, an ancestor group, or `system`.
4. **The guard passes** — the transition's guard (if any) allows the move.
5. **No trap** — the target is not an unbound computer state: `turn = computer`,
   not terminal, and no `handler`.

If several transitions join the same two states, one of them passing rules 3
and 4 is enough. Every caller — operator or not — is held to all five
rules. Sending the
state the ticket is already in is not a move and passes untouched.

A refusal is a GraphQL error whose message names the rule:

| Rule | Message |
|---|---|
| 1 | `ticket move denied (rule 1: same workflow): target state "Done" is not in kind "bugs"` (or `… not in template "…"`, or `… target state "…" not found`) |
| 2 | `ticket move denied (rule 2: edge exists): no transition runs from "Open" to "Done"` |
| 3 | `ticket move denied (rule 3: caller admitted): transition "Approve" needs one of: approver, kind:plugin` |
| 4 | `ticket move denied (rule 4: guard passes): <the guard's own message>` |
| 5 | `ticket move denied (rule 5: no trap): target state "Fixing" is a non-terminal computer state with no handler` |

When an admitted transition's guard fails, the guard's message is what you see
(rule 4), even if another transition between the same states would have needed a
role you lack.

**Moved since it was read.** The server writes the move only if the ticket is
still in the state it checked. If another caller moved the ticket in between, the
mutation fails with `ticket <id> moved since it was read; nothing was written` —
no other field in the patch is written either. Re-read the ticket and decide
again.

**Taking an unassigned ticket (`ifUnassigned`).** To let several workers take work
from the same queue without overwriting each other, `updateTickets` and every
typed kind's `update<Kind>` accept an optional `ifUnassigned: Boolean` argument
(absent and `false` are the same). With `ifUnassigned: true` the input must name
the assignee — `assigneeId` set to a user — or the mutation is refused with
`ifUnassigned needs assigneeId in the input`. The write then applies only if the
ticket's `assignee_id` is still NULL when the server writes it; otherwise nothing
in the patch is written and the mutation fails with `ticket <id> is already
assigned; nothing was written`. A refused typed kind update writes none of the
kind's own columns either.

When the same mutation also changes `stateId`, the move's own condition applies
alongside `ifUnassigned`: the one write applies only if the state is still the
one the move rules checked and the assignee is still NULL. If it does not apply,
the error says which condition lost: `ticket <id> moved since it was read;
nothing was written` when the state changed, the already-assigned message
otherwise.

Releasing a ticket is an ordinary update that sets `assigneeId` to null; it
takes no argument.

On create (`createTickets`, `create<Kind>`) a ticket may start in any state of
its own workflow: only rules 1 and 5 apply, to the `stateId` you send or to
the kind's default state the server stamps when you send none.

Every move the server decides — allowed or refused — leaves one `TicketLog` row
of kind `transition` (status `ok` or `denied`). See [Tickets](tickets.md#transitions).

## Delete

`delete<T>(id: ID!)` returns `Boolean!` — `true` once the row is gone and the
after-delete hooks have run.

```graphql
mutation {
  deleteUsers(id: "8b1d2c4a-…")
}
```

```json
{ "data": { "deleteUsers": true } }
```

```sh
curl -s https://omni.example.com/query \
  -H "Authorization: Bearer $OMNI_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"query":"mutation { deleteUsers(id: \"8b1d2c4a-…\") }"}'
```

```json
{"data":{"deleteUsers":true}}
```

## Validation, scoping, and events

Mutations run through the engine's hook phases — before/after create, update,
delete. This is where `@scoped` access control is enforced (a caller can't create a
row in a group they don't belong to, or update/delete a row outside their scope),
where validation rules fire, and where derived columns like the ltree `path` are
materialized. None of it lives in the resolver; the resolver just calls the data
source between hook phases. See [Hooks & lifecycle](hooks-and-lifecycle.md) and
[Permissions & scoping](permissions-and-scoping.md).

Every mutation also feeds the eventbus: a successful create/update/delete fires a
`<table>.<action>` event (`<table>.inserted`, `.updated`, `.deleted`) that
subscribers receive in realtime. See
[Subscriptions & events](subscriptions-and-events.md).

## How garnish runs mutations

garnish's `gqlsource` package issues mutations through the same `doGraphQL`
transport as queries (`app/server/gqlsource/gql.go`): a POST to the `/query`
endpoint with `Authorization: Bearer <key>` and the `{query, variables}` envelope,
the response's `data` field unmarshalled, GraphQL-level errors surfaced as a Go
error. The one-shot client `gql.Client.Execute` (`app/server/gql/client.go`) is the
same call for operations that aren't bound to a paging widget. garnish builds the
mutation document and passes the input object as a variable — it does not embed
secrets or user input as inline literals.

## See also

- [Queries & filtering](queries-and-filtering.md) — the read side and the filter input.
- [Files & storage](files-and-storage.md) — file tables use `requestUpload<T>` /
  `confirmUpload<T>` / `delete<T>` instead of `create<T>`.
- [Hooks & lifecycle](hooks-and-lifecycle.md) — where validation and derived
  columns happen.
- [Subscriptions & events](subscriptions-and-events.md) — the events a mutation fires.
