# Permissions & scoping

This is the security-critical page. omni's access control is **default-deny**:
nothing is permitted until a rule, a membership, or a grant says so, and an
unauthenticated request sees nothing. There are three layers, enforced at
different points in the request:

1. **The permission engine** — RBAC + ABAC: may this user perform this *action*
   on this *resource type* at all? A coarse table-level gate.
2. **`@scoped` enforcement** — multi-tenant row isolation: of the rows in a table,
   which belong to the caller's groups?
3. **FileAcls** — file- and folder-level grants for the storage subsystem.

All three are wired through the engine's [hooks](hooks-and-lifecycle.md), so
there is no resolver path that forgets to check.

> This page supersedes the older `docs/permission-model.md`.

## Where each layer is enforced

| Layer | Phase(s) | What it checks |
|---|---|---|
| Permission engine | `before_*` on **every** table (wildcard) | `(user, action, resource type)` against role rules |
| `@scoped` | `before_list`, `after_read`, `before_create`, `before_update`, `before_delete` | row `group_id` ∈ caller's **Visible** set (Direct memberships expanded to their subtrees) |
| FileAcls | resolver-level (`effectivePermission` query) | principal-matched grant level on a file/folder |

The permission hook is registered on the wildcard table `"*"`, so it dispatches
**before** the table-specific scoping hooks within a phase (see
[Hooks & lifecycle](hooks-and-lifecycle.md) for the ordering rule). The mapping
from engine phase to permission action: list/read → `read`, create/update →
`write`, delete → `delete`, subscribe → `subscribe`.

---

## The permission engine (RBAC + ABAC)

The model is **RBAC** — roles defined within a hierarchy of groups — with
per-rule conditions judged against the row being written. The DSL defines the *structure*; the
**database defines the policy** — which roles exist, what they grant, and under
what conditions are rows an admin changes at runtime, with no redeploy. The
engine (`internal/permissions/`) is hand-written, not generated: there is exactly
one implementation, it is security-critical, and the DSL cannot usefully describe
it.

### The data model

Five tables carry the policy. They are ordinary DSL tables — the generator treats
them no differently — but the engine and the bootstrap assume this shape.

| Table | Holds |
|---|---|
| `Users` | accounts (humans and plugins); `permission_version` for cache invalidation |
| `Groups` | the org hierarchy, stored as a Postgres `ltree` `path` |
| `GroupRoles` | a named role *defined within a group* (e.g. "admin" of group X) |
| `RolePermissions` | one rule: `resource`, `action`, `effect`, optional `conditions` |
| `Memberships` | a user holds a group-role in a group (user × group × group-role); `origin` says who granted it |

Groups nest arbitrarily. `ltree` makes "is X an ancestor of Y" a single indexed
operator (`@>`), so a role granted on a parent group can apply to every
descendant.

A role is defined in exactly one group (`GroupRoles.group_id`), and it may
only be held in that group: a `Memberships` row's role is defined in the
row's `group_id`; a `SignupRules` row that names both a group and a role
names a role defined in that group; and a `GroupMappings` row's role is
defined in its `group_id`. A role may only move to another group while no
membership, sign-up rule or group mapping names it. The server enforces
the invariant on every write path — GraphQL and direct SQL alike — and
reports pre-existing rows that break it at boot without changing them.

`Memberships.origin` is null when a person granted it (UI, AccessRequest,
CLI) and `connection:<name>` when that connection's SCIM sync manages it.
The rule a sync lives by: it removes only what it created. A sweep
deletes managed rows no mapping implies anymore and never touches a row
with a null origin or another connection's origin (see
[Auth & identity](auth-and-identity.md) "Provisioning (SCIM push)").

### Resources and actions

A **resource** is a lower-cased table name (`invoices`, `users`, …) — for
handler invocation, `handler:<name>` (the lower-cased handler name) — or one
of two pseudo-resources, which are not tables and are only ever asked about
with `write` at a group's path: `schema`, for schema-fragment writes (see
[Schema management](schema-management.md#group-fragments): a role granted
`write` on `schema` in a group may alter that group's fragment and every
descendant's), and `sharedfilters`, for curating shared saved tree filters
(a role granted `write` on `sharedfilters` in a group may change, unshare or
hand on the filters shared with that group and every descendant; see
[Saved tree filters](#saved-tree-filters)). An **action** is `read`, `write`, `delete`, `subscribe`,
`invoke`, `transition`, `assign`, or `change_owner`. A rule reads as
"*effect* the *action* on *resource*, when *conditions* hold."

The operation a request performs maps to one of those actions:

| Operation | Action |
|---|---|
| list query, single-row read, FK/relation read | `read` |
| `createX` (and its bulk form) | `write` |
| `updateX` (and its bulk form) | `write` plus whichever ticket actions its changed columns require (see below); non-ticket tables just `write` |
| `deleteX` | `delete` |
| subscription | `subscribe` |
| `POST /plugin/<handler>` (by any caller) | `invoke` on `handler:<name>` |
| `publish` on a `granted` or `scoped` channel | `write` on `channel:<declared name>` |
| `events(types: [<channel>])` on a `granted` or `scoped` channel | `subscribe` on `channel:<declared name>` |
| ticket state change (`state_id`) | `transition` on the ticket's resource |
| ticket reassignment (`assignee_id`) | `assign` on the ticket's resource |
| ticket owner change (`owner_user_id`) | `change_owner` on the ticket's resource |

A channel is declared by a `channel` block in the schema; its declared name —
pattern included, so `channel:chat.*` covers every room — is the resource. An
`open` channel skips the engine (any authenticated caller), and an undeclared
channel is refused outright. See
[Subscriptions & events](subscriptions-and-events.md#ephemeral-pubsub-publish-without-a-row).

Create and update are **not** distinguished — except on tickets, where an
update additionally requires the baked-in ticket actions for the anchor
columns it actually changes. Only `delete`, `subscribe`, `invoke`, and the
three ticket actions get their own actions. A plugin holds a
role like anyone else: at registration the server ensures a `plugin:<name>`
role in the root group and binds the plugin's `Users` row to it, so the
plugin authorizes through the engine — reads, writes, subscriptions, and
handler invocations alike. There is no per-user grant and no plugin bypass.

### Ticket actions

Three permission actions are baked into the ticket primitive for every
kind, typed and templated alike: `transition` (changing `state_id`),
`assign` (changing `assignee_id`), and `change_owner` (changing
`owner_user_id`). They authorize on the same resource a write of that
ticket uses — the kind's lower-cased name (`transition bugs`,
`assign tasks`) — so a role can move tickets without editing them, or
edit them without moving them. On an update the engine checks which
anchor columns the patch actually changes (a value equal to the stored
value is not a change): each of the three columns changed requires its
action, any other column changed requires `write`, and a patch changing
only `state_id` needs `transition` and not `write`. Creates stay
`write` only, with one exception: a create that names another person
as the owner — an `ownerUserId` other than the caller's own user id —
needs `change_owner` on the kind at the ticket's group, for every
caller. And `change_owner` on an update is not enough on its own:
changing a ticket's owner is refused to agents and plugins outright
(unless the caller is a human acting by hand), before the permission
check. A denial is audited like every other denial; a denied
state move also lands in `TicketLog` with status `denied`.

`transition` is **necessary and no longer sufficient**. It is the coarse
gate and is checked first; after it the server applies the workflow's move
rules — same workflow, an edge exists, the edge's `roles` admit the caller,
its guard passes, no trap state — which narrow `transition` and never grant
it. A named entry in an edge's `roles` is held with the same reach as a
permission grant: a membership in the ticket's group, an ancestor of it, or
the root `system` group. See [Tickets](tickets.md#transitions) and
[Mutations](mutations.md#moving-a-ticket).

Existing installs were grandfathered once, at the upgrade that introduced
the actions: the first boot copied every `write` rule on a ticket
resource (the anchor `tickets` and every ticket kind in the merged
schema, plugin-fragment kinds included) into `transition`, `assign` and
`change_owner` rules for the same role, resource, effect and conditions,
so no state move stopped. The copy runs only while no rule anywhere holds
a ticket action, so later boots never re-widen a role an admin narrowed
(`grandfatherTicketActions`, `cmd/omni/ticketactions.go`). From then on
the actions arrive with the vocabulary: bootstrap seeds `system_admin`
with them on core ticket kinds, and approving a plugin's schema fragment
grants the three on each `ticket` block it declares to `plugin:<name>`
and to `system_admin`, alongside the four table actions (a group
fragment's apply does the same for the applying role). Revocation of a
dropped kind removes them with the table actions.

### Resolution

For a request `(user, resource, action)` the engine
(`internal/permissions/engine.go`):

1. **Checks its cache**, keyed by `(user, permission_version, resource, action,
   target path)`. The path is part of the key because the resolver filters by it.
   Each `Users` row carries a `permission_version` integer; bumping it on any
   membership or role change invalidates that user's cache entries naturally. The
   *rule set* is cached; the *decision* is recomputed every call, because it can
   depend on the resource instance.
2. **On a miss, runs the resolver** — the ltree-walking query that joins
   `Memberships → GroupRoles → RolePermissions`, keeps every membership whose
   group is an ancestor of (or equal to) the target group, and returns each rule's
   `effect`, `conditions`, and `depth` (ltree level). An empty target path means
   the resource is unscoped: the hierarchy filter is skipped and all of the user's
   rules contribute.

   **A grant always reaches the subtree.** Granted on a group, a role's rules
   apply to that group and every descendant; there is no per-role opt-out. To
   hold power at a parent without reaching its children, define the role on a
   sibling group or on each child instead. (An `inheritable` flag on
   `GroupRoles` once existed; it was never enforced and was removed.)
3. **Applies precedence — deny wins.** Any applicable `deny` (unconditional, or
   conditional with its condition satisfied) denies outright. Otherwise an
   applicable `allow` allows. Rules are evaluated deepest-group-first for
   deterministic, depth-sensitive ordering, but depth never overrides a deny.
4. **Evaluates conditions** for any conditional rule against the row(s) of the
   write being authorized — the row as it will be written on create, the stored
   row on delete, and the stored row plus the patched row on update and ticket
   actions (see [Conditions](#conditions)). A conditional allow applies only
   when it holds for both rows; a conditional deny applies when it holds for
   either. Requests that reach the engine with no row (reads, subscribes,
   invokes) skip conditional rules — no condition can be stored for those
   actions, so nothing is lost.
5. **Defaults to deny** when nothing matched.

The engine's two invariants: *Authorize is default-deny — true only when an
applicable allow is found and no applicable deny is*; and *an explicit deny always
outranks an allow, regardless of group depth or rule order.*

`POST /access/explain` reports which memberships counted and which rules matched for one
(user, resource, action, group) question — see [Access explain](access-explain.md).

The root query `canPerform(resource, action, groupId)` answers the same question for the
caller: without `groupId`, whether they hold the grant anywhere, which is what a read or a
handler's invocation asks; with it, whether they hold it for that group (in it, above it or
in the root group), which is what a write to one of its rows asks. A group that does not
exist is an error. A plugin that serves several groups asks it as its caller:
[Plugins](plugins.md#one-plugin-several-groups).

Per row, the `_access` field on every row type answers what the caller may
change on that row as it is stored now — `writable`, `delete`, `moves` —
using the same decisions this section describes, without recording
anything. See [Row access](row-access.md).

### Conditions

A `RolePermissions.conditions` value is the JSON object of a glimmer
`predicate` node — what `json.Marshal` of the node gives — or null for an
unconditional rule:

```json
{"op":"and","args":[{"op":"lte","ref":"row.amount","val":"50000"},{"op":"eq","ref":"row.owner_user_id","val":{"ref":"actor.id"}}]}
```

The refs are `row.<column>` (a column of the rule's resource by its stored
column name; for a ticket kind, the columns of the ticket anchor and of the
kind), `actor.id`, and `actor.kind` (`human`, `plugin`, `service`). A
comparison's value may be a literal or a ref value naming one of the same
refs (`{"ref":"actor.id"}` above). Nothing else is a valid ref.

Conditions are accepted only on `write`, `delete`, `transition`, `assign`
and `change_owner`, and only for a table or ticket kind of the schema:
those are the actions judged against a row, and `read`, `subscribe`,
`invoke`, `handler:<name>`, `channel:<name>`, `schema` and `sharedfilters`
have no row to judge. Writing a rule with a condition validates the action,
the resource, that the text parses as a predicate, and that every ref is in
the vocabulary above with each `row.<column>` naming a real column; an
update that changes only the action or the resource re-validates the stored
condition against the new pair.

Enforcement reads the stored row only when at least one resolved rule for
the request carries a condition. Create is judged against the row as it
will be written; delete against the stored row; update and the three ticket
actions against the stored row and the stored row with the patch applied.
A conditional allow applies only when it holds for both rows; a conditional
deny applies when it holds for either. Precedence is unchanged: any
applicable deny refuses, otherwise an applicable allow allows. Group-anchored
writes evaluate the same way at each target path.

Evaluation is fail-closed: a stored condition that does not decode, or
names a ref outside the vocabulary, makes the request fail with an error
naming the rule, never an allow. At boot the server counts
`RolePermissions` rows whose condition does not validate and logs the count
when it is not zero, without changing or deleting them.

> **Upgrade note:** the previous format (`{"operator":"and","rules":[…]}`,
> `{{user.id}}` placeholders) is not converted. Stored conditions in that
> format do not validate; they fail closed at enforcement and are counted at
> boot. Rewrite them in the predicate form above.

### No bypass: operators are checked like everyone

There is no master key. An operator is a person who holds `system_admin`
in the root `system` group, checked by this same engine — workflow edges,
group scoping, and personal tables all apply to an operator like anyone
else (see [Auth & identity](auth-and-identity.md)).

### The bootstrap

A fresh database has no policy, so nothing is permitted. The binary self-bootstraps
on every boot (`generated/bootstrap`, idempotent), seeding:

- a root **`system`** group (its `ltree` path is `system`);
- a **`system_admin`** role in that group;
- the `system_admin` role granted an `allow` rule for `read`, `write`, `delete`,
  and `subscribe` on every policy/core table, plus `write` on the
  `sharedfilters` pseudo-resource (a curator of every group's shared saved
  tree filters).

> **Verify before relying on this:** the seeded resource list in
> `generated/bootstrap/bootstrap.go` is a fixed slice
> (`apikeys, attachments, grouproles, groups, memberships, persons,
> rolepermissions, signuprules, users`) — it does **not** cover every table in an
> arbitrary schema, and the current bootstrap does **not** create a default admin
> *user* or membership (the older permission-model doc claimed it did). A real
> deployment grants a human the `system_admin` role via a membership out of band
> (e.g. the `apikey` / `signup-rule` CLI paths or direct seeding).

### Group-anchored writes

Reads and subscribes authorize with an **empty target path**, so a grant held in
any group reaches the table-level gate; row-level isolation for reads then comes
from the `@scoped` layer and, for the identity tables, from the rules in
[Identity tables](#identity-tables). Writes to the tables that decide identity and authority are anchored
instead (`writeScope` in `cmd/omni/writescope.go`, installed as the engine's
`WriteScope`):

- **Memberships, GroupRoles, SignupRules** anchor at the row's group, and
  **RolePermissions** at its role's group. Moving a row needs a grant covering
  both its old and its new group. A NULL group (a global signup rule) or an
  unplaced group anchors at the root.
- **AccessRequests** anchor at the row's group like Memberships: the anchor's
  `group_id` routes the request, so a Sales admin sees Sales requests and a
  root admin sees the plugin requests filed in `system`.
- **Groups** anchor at the group itself and, when a write sets a path, at the new
  parent. A new top-level tree is a root decision.
- **Users, ApiKeys, OAuthIdentities, Plans, Plugins, AuditEvents** have no group of
  their own and need a grant in the **root** group: writing any of them is enough
  to take over an account.
- **Every other table that carries a `group_id` column** anchors a write at the
  row's group for every caller, not only a bound one: an update or delete at the
  stored row's group; an update that moves the row at the old group and the new
  one; a create that names a `group_id` at that group. A create that names no
  group keeps the table-level check, because the scoped fill that follows picks
  the caller's own group. A missing stored row is not anchored: an update or
  delete of an id that does not exist goes to the table-level check. Only a
  grant held in the row's group, in a group above it, or in the root group
  allows the write — a grant held in an unrelated group does not, and a plugin
  caller whose Visible set is every group needs such a grant too.

A grant reaches a target when it is held in that group or an ancestor, or in the
root `system` group, which reaches every tree. A role named `system_admin` exists
only in the root group: creating, renaming, or moving one elsewhere is refused, and
the operator gate (`hasSystemAdmin`) requires that role in the root group. The
`template` and `origin` columns on `GroupRoles` are server-written only — the
module-enable sync stamps the first, approvals stamp the second, and a client
write that sets either is refused. For the personal-group refusals on those
ordinary writes, see [Personal groups](#personal-groups).

### Role templates, enable-for-group, and access requests

Roles stay the only grant unit: users request **roles**, never permissions.
A plugin that ships tenant-facing pages declares its tenant roles once, as
`roles.txt` beside `permissions.txt` (see [Plugins](plugins.md)), and each
tenant instantiates them by enabling the module for its group
(`POST /plugins/enable {"id", "group_id"}`, gated by the ordinary write
scope above). Re-enabling syncs to the current template without touching
memberships.

After signup, access changes through **AccessRequests** tickets
(`requested → approved | denied`, converged by the server). Approval is the
transition, and it carries the admin's chosen payload. Only a signed-in person
decides one (`POST /accessrequests/approve|deny`): a plugin key, a service
account, the operator token and a delegated token are all refused, so no
plugin can approve a request (its own included) and every decision names the
person who made it. The refusal is itself a `denied` trail row.

The two edges are the **only** way a request changes state. An update that
changes `state_id` on a request — `updateAccessRequests` or the generic
`updateTickets` — is refused, whoever the caller is and however much
`transition` they hold: the mutation cannot carry the approver's mode and
role, so the ticket would read `approved` while no membership, grant or role
was written. A request is also filed in one state only (`requested`). The
grant is the decision; the state is its record. See
[Tickets](tickets.md#accessrequests--the-access-ticket).

- `membership` — a role request becomes one `Memberships` row. The only
  mode valid for a role request.
- `extend_role` — a grants request folds into an existing role in that
  group; the missing `RolePermissions` rows are added. The result reports
  how many members the role has ("adds write on invoices to Editor, held
  by 12 users"), and the ticket's approval comment records it.
- `new_role` — a grants request answered with an **exception**: a
  `GroupRoles` row named `request:<ticket short id>` with `origin` = the
  ticket, the rules, and one membership. Exceptions are visible by
  `origin IS NOT NULL` for later folding. A plugin request (always a
  grants request on `plugin:<name>`) approves only as `extend_role` onto
  that role.

Denied writes nothing. Every approval and denial lands in the audit trail,
and every grant change bumps the principal's `permission_version`. A
request for a role that carries `deny` rules gets a warning comment on
the ticket naming them, so the approval screen says what else an approval
changes.

The grouping rule: **a subgroup is for rows with a different owner; a role
is for the same rows with different access.** Reaching for a subgroup when
the rows have the same owner splits visibility for no isolation gain —
define a role in the group instead.

### Record mode

A server config key `plugin_permissions = enforce | record` in the ini
(default `enforce`) switches plugin-denial handling. Under `record`, a plugin
denial is logged and audited as `permission.observed` — naming the plugin, the
resource, and the action — and the request proceeds. This exists for the mci
checker's dynamic pass and for migrating a deployment; it is never the default.

---

## `@scoped` default-deny scoping

A table marked `@scoped` is closed by default. A nested inverse list is
scoped as the child table's own list: it returns only the children the
caller may list directly. The same holds for `@personal` tables.
`RegisterScopedHooks`
(`internal/engine/scoped_hooks.go`) installs enforcement on every `@scoped` table,
driven by a `GroupResolver` that returns the caller's `GroupSet` — the **Direct**
memberships plus the **Visible** set (Direct expanded downward to the whole
subtree beneath each, deduplicated; an unauthenticated caller gets empty
sets, and a plugin caller gets every group in both). A membership in a group
reaches every child group beneath it; exact membership is never required.

`GroupSet` also carries **Ancestors**: every group strictly above each Direct
group, deduplicated (every group for a plugin caller, empty
for an unauthenticated one). `groupResolver` fills all three from one query.
`Ancestors` is used only where something offered at a group reaches the
groups beneath it — a [saved tree filter](#saved-tree-filters) shared at
`acme` reaches a member of `acme.sales` — and **`@scoped` enforcement never
reads it**: a membership still sees neither its parent's nor its sibling's
rows. The five `@scoped` enforcement points:

- **`before_list`** — injects the caller's **Visible** set as
  `ListOptions.GroupScope`, restricting the SQL to rows whose `group_id` is in
  the set. **No membership ⇒ no rows.** A `nil` scope means "unscoped"; an empty
  (non-nil) scope means "no access" — the two are distinct.
- **`after_read`** — drops any row whose `group_id` is outside the caller's
  **Visible** set. This is what gates **single-row paths** (get-by-id, FK joins)
  that never went through the list SQL filter. It also fires on each list row,
  where it is a redundant no-op (the list SQL already filtered).
- **`before_create`** — rejects an inbound `group_id` outside the caller's
  **Visible** set. If **no** `group_id` is supplied and the caller holds
  **exactly one Direct** membership, that group is auto-filled (keyed on Direct,
  not Visible, so a parent-group admin stays a single-group caller); a
  multi-group caller must specify, and a no-group caller is blocked. The
  create input keeps `group_id` optional so a create that omits it reaches
  this fill instead of failing GraphQL validation.
- **`before_update`** — if the update carries a `group_id`, rejects one outside the
  caller's **Visible** set (this guards row *moves*). A write to a row the
  caller cannot see is authorized and answered exactly like a write to an id
  that does not exist: the permission hooks run with the row treated as
  missing (no anchor at the hidden row's group), and only then does the write
  answer as a missing id — same result, same error text, nothing written, no
  event published, no audit or `TicketLog` row naming the hidden row. This
  covers the ticket anchor, every ticket kind, and the generic `tickets`
  update.
- **`before_delete`** — intentionally a no-op at this seam: resolving row existence
  here would leak whether a row outside the caller's groups exists. A delete of
  a row the caller cannot see is authorized and answered exactly like a delete
  of an id that does not exist, the same way as `before_update`. A row the
  caller can't see is indistinguishable from one that doesn't exist.

Parent and link-endpoint readability: creating or moving a ticket under a parent
requires the caller can read the parent; both ends of a `TicketLinks` row must be
readable by the caller. Failures report "not found" so existence does not leak
across groups. Parent visibility on create and reparent is checked only for `@scoped` hierarchies; a hierarchy table without a `group_id` column has no membership to check.

### The two gates read the tree in opposite directions

Gate 1 (permission grants) walks **up**; gate 2 (row visibility) expands **down**.
Both agree that every grant reaches the whole subtree beneath its group:

```
                    system
                   /      \
                acme      globex
               /    \
        acme.sales  acme.support

gate 1 (grants walk UP to the anchor):
  write anchored at acme.sales ──needs──▶ grant in acme.sales OR acme OR system
                                            (mg.path @> target)

gate 2 (visibility expands DOWN from the membership):
  membership in acme ──sees──▶ acme, acme.sales, acme.support
                                never globex, never system itself
```

So a role granted on `acme` authorizes a write anchored at `acme.sales`, and the
same membership makes `acme.sales` rows visible — no placeholder membership in
every subgroup needed. A membership in a leaf (`acme.sales` alone) sees neither
its parent nor its siblings. The tenant boundary is untouched: expansion is
downward only, and `system.globex` is never a descendant of `system.acme`.

> A subtle but load-bearing detail: a row's `group_id` comes back from pgx as a
> `[16]byte`, not a string, so the comparison normalizes it to a canonical UUID
> string (`groupIDString`). Get this wrong and every scoped read silently rejects.

Scoping is **inert unless wired**: without a `GroupResolver` passed to
`engine.New` (`Config.Groups`), `@scoped` tables behave like unscoped ones at the
engine boundary — `group_id` is never auto-filled and reads aren't isolated. The
binary always wires one (`groupResolver` in `cmd/omni/main.go`).

---

## `Personal` tables

A table marked `@personal(recipient_id)` is closed by recipient. Every row
belongs to one user, and the server — never a page filter — enforces it.
`RegisterPersonalHooks` (`internal/engine/personal_hooks.go`) installs
enforcement on every `@personal` table, driven by `auth.UserFromContext`.
A plugin caller is unrestricted (the same bypass the
scoped hooks use for the all-groups case). The enforcement points:

- **`before_list`** — injects the caller's id as
  `ListOptions.OwnerScope{Column, UserID}`, restricting the SQL and the
  stub to rows whose column equals the caller. **No user ⇒ no rows** (an
  empty result, like an empty group set), never an error that leaks the
  table's existence. A `nil` scope means "unscoped"; a non-nil scope with
  an empty `UserID` means "no access".
- **`after_read`** — drops any row whose column is not the caller's id, as
  if absent. This gates single-row paths (get-by-id, FK joins) that never
  went through the list SQL filter.
- **`before_create`** — a human caller's row gets the column set to the
  caller's id; a supplied different value is rejected. `scope` is forced
  to `'user'` for a human caller when the table carries a `scope` column.
- **`before_update` / `before_delete`** — the column is immutable, and the
  row must be the caller's (the engine's read-before-write path plus
  `after_read` already refuse another user's row; the explicit check stops
  a direct storage path from bypassing it).

Subscriptions obey the same boundary: an event for a `@personal` table is
delivered only when the event's row carries the subscriber's id in the
column; when the event carries no row, the resolver reads the row by id
with the subscriber's context and drops the event when that read returns
nothing. A human caller can never list, read, update or delete another
user's row, and never receives another user's row on events. See
[Notifications](notifications.md) for the table that uses this.

---

## Personal groups

A personal group is a person's own group inside an org: a place for rows that
belong to that person alone, without a membership in every group they work in.
The GraphQL mutation `ensurePersonalGroup(groupId: ID): ID!` returns the
caller's own group in an org, and creates it when it does not exist.

**The org.** The org is the group directly under the root `system` group, and
group paths come in two shapes:

- for a path that starts with `system.`, the org is `subpath(path,0,2)` — for example, `system.acme.sales` gives `system.acme`;
- for any other path, a top-level tree, the org is `subpath(path,0,1)` — for example, `toporg.sales` gives `toporg`, and `toporg` gives itself.

For a person whose only membership is in the root `system` group, the root is the org: a call with the root group itself gives the root as the org, and the personal group is a direct child of `system` (`system.<one label>`). A personal group directly under the root has the same path shape as an org, so when the target group is itself a personal group — or lies under one — the org is resolved from that personal group's own `org_id` instead of the path shape.

```
system
├── <person> (personal group, direct child of system)
└── acme
    ├── acme.sales
    ├── acme.support
    └── <person> (personal group, direct child of acme)
```

**The call.** `groupId` must be a group the caller can see. When `groupId` is omitted, the caller's billing group is used; with neither, the call is refused with a message that says there is no billing group.

It acts only for the caller and names no other user: a person calls it directly, or a plugin calls it for them with a delegated token (see [Plugins](plugins.md), "Acting as the caller"). A plugin's own key, a service account and an unauthenticated caller are refused. It needs no grant on `Groups`, `GroupRoles` or `Memberships`, because the server writes the group itself.

**The group.** It is a direct child of the org, with `kind = personal` so group pickers can leave it out. Its name is the person's name, or their email when they have no name. `Groups.owner_user_id` records the person and `Groups.org_id` records the org; the server writes both. `@unique(owner_user_id, org_id)` allows at most one per person per org, also when two calls race.

**Membership and closure.** The owner is the group's only member, through `owner_user_id`. There are no `Memberships` or `GroupRoles` rows in it. The ordinary writes refuse all of the following, for every caller:

- a membership or group role in a personal group;
- creating a group under a personal group, or placing one there;
- moving a personal group;
- setting `kind = personal`, `owner_user_id` or `org_id`.

**Rights.** Rights are resolved at check time from the person's direct memberships at or under the org: the roles the person holds through direct memberships in groups at or under the org also reach their personal group. This holds for permission rules and for workflow edge roles. A change to those memberships or roles applies at the next check; nothing is copied or kept in step.

**Who can read rows in it.** This follows from today's scoping:

- the owner (their personal groups join their Visible set, never their Direct set);
- anyone with a direct membership in the org or above it — direct members of the org or above with the read grant;
- plugins.

A person whose memberships are only in other sub-groups of the org cannot read them: sibling sub-group members cannot read them.

**Billing.** Spend for work in a personal group is charged as before, to the person's billing group (see [Quotas & rate limits](quotas-and-rate-limits.md)). A personal group is never a billing group: derivation skips it, and setting `Users.billing_group_id` to one is refused.

**Out of scope.** A disabled or deleted user's personal group stays.

---

## `TicketComments` audience filter

On top of `@scoped`, ticket comments carry a second row filter: the audience.
`RegisterCommentVisibility` (`internal/engine/comment_visibility.go`) applies
it to every read path the way `@personal` does. A `group`-audience comment is
visible only to a caller whose resolved groups contain `audience_group_id` —
that is, a `Memberships` row in that group or in any ancestor of it, since a
membership reaches the whole subtree — and always to its own author. An
`external` comment is visible to anyone who can read the ticket. A plugin
caller is unrestricted.

- **`before_list`** — ANDs `audience = 'external' OR audience_group_id IN
  (visible groups) OR author_id = caller` onto the query (lists, aggregates,
  grouped counts).
- **`after_read`** — drops a hidden row as if absent: by-id reads, relation
  traversal (`parent`, an attachment's `comment`, a mention's `comment`) and
  prefetch. A sibling-group member sees neither the row nor its id.
- **Subscriptions** — the event gate re-reads the comment with the subscriber's
  context and drops the event when the row is hidden from them.

A group comment with no `audience_group_id` is visible only to its author, so
the boot backfill (see [Tickets](tickets.md#comments)) stamps legacy rows.

---

## Saved tree filters

`SavedTreeFilters` is not `@scoped`: a filter is private to its author
(`shared_group_id` null) or shared with a group. `RegisterSavedFilterHooks`
(`internal/engine/saved_filters.go`) applies the row rule on every read path
the way the comment audience filter does — `before_list` ANDs
`owner_user_id = caller OR shared_group_id IN (Visible ∪ Ancestors)` onto the
query, `after_read` drops a hidden row as `savedtreefilters: not found`, and
the subscription gate delivers an event to whoever may see the row before
or after the change. So a
shared filter reaches members of its group, of every group beneath it and of
every group above it (the direction grants travel, not the direction `@scoped`
rows are visible). No identity sees nothing; a plugin caller is
unrestricted.

Writes sit on top of the table gate: a private filter is changed only by its
author; a shared one by its author or a **curator** of its group — a caller
the engine allows `write` on `sharedfilters` at that group's path. A curator
who is not the author may only unshare. Each person's default filter is a
`@personal` pointer (`SavedTreeFilterDefaults`). See
[Saved tree filters](saved-tree-filters.md) for the whole rule set, the
curator grant and the grants an ordinary role needs.

---


## Identity tables

The identity tables (`Groups`, `GroupRoles`, `RolePermissions`,
`Memberships`, `SignupRules`, `Users`, `ApiKeys`, `OAuthIdentities`,
`OAuthGrants`, `OAuthClients`) are not `@scoped` and have no group of
their own to scope on, yet they are row-filtered on every read path the
way `TicketComments` and saved tree filters are: `before_list` narrows
lists, aggregates and grouped counts; `after_read` drops a hidden row as
if it were absent (a by-id read or relation traversal answers `null` with
no error, exactly as an id that does not exist does, and a list omits
it); and the subscription gate drops events for rows a subscriber
may not see. The table-level `read` grant stays the first gate — without
it nothing is readable, as before. A caller with no identity sees nothing,
and there is no bypass by caller kind: a plugin or service account passes
because of the grants and memberships it holds, like a person.

Three terms:

- **Reach** — the caller's `Visible` groups together with their
  `Ancestors` (what `savedFilterReach` computes): every group the caller
  holds a membership in, every group beneath one, and every group above one.
- **Orgs** — for each of the caller's *direct* groups, the group directly
  under the root `system` group on its path; for a path that does not start
  with `system.`, the top of its own tree. `system` itself belongs to no
  org.
- **Root reader** of a table — a caller the permission engine allows
  `read` on that table with the root group's path as the target path, i.e.
  a grant held in the root group.

A root reader of a table sees every row. Otherwise a row is visible when:

- **Groups** — its id is in the caller's reach; or it lies at or under one
  of the caller's orgs and its `kind` is not `personal`; or its
  `owner_user_id` is the caller.
- **GroupRoles** — its `group_id` names a group visible under the
  `Groups` rule.
- **RolePermissions** — its role (`group_role_id`) is visible under the
  `GroupRoles` rule.
- **Memberships** — its `group_id` is in the caller's reach, or its
  `user_id` is the caller.
- **SignupRules** — its `group_id` is in the caller's reach. A rule with
  no group is visible to root readers only.
- **Users** — its id is the caller, or that user holds a membership in a
  group in the caller's reach.
- **ApiKeys**, **OAuthIdentities**, **OAuthGrants** — its `user_id` is the
  caller.
- **OAuthClients** — root readers only.

The server's own paths are not narrowed: sign-in and `findOrLink`,
access-request approval, SCIM, the delegation minter, `EnrichIdentity` and
the operator commands read these tables through SQL or the data source
underneath GraphQL, where no hook runs. The auth plugin reads through
GraphQL as a plugin identity and is a root reader because its
`plugin:<name>` role is held in the root group. A GraphQL call with no
caller in context sees nothing.

`AuditEvents`, `Plans` and `Plugins` are not covered by these rules.


## FileAcls — file & folder grants

The storage subsystem layers a second grant model on top of `@scoped` (the `Files`
table is itself `@scoped` by group). A **`FileAcls`** row grants a **principal** a
**level** on a specific file or on a folder (and, transitively, its whole subtree):

- **principal:** `user:<uuid>` | `group:<uuid>` | `*` (everyone)
- **level:** `manager` | `edit` | `comment` | `view`
- **target:** either a `file_id` (file-level grant) or a `folder_id`
  (folder-level grant, applying to that folder and **all descendant folders** via
  `ltree`).

The caller's **effective level** on a file is computed by the
`effectivePermission` GraphQL query (`cmd/omni/main.go`): it takes the **maximum**
across all matching ACL rows — direct file grants plus grants on any ancestor
folder — where the principal matches the caller directly (`user:<me>`), via the
wildcard (`*`), or via any of the caller's group memberships (`group:<g>`). The
file's **owner** (`Files.owner_user_id`) sits implicitly **above `manager`**. The
query returns one of `owner` | `manager` | `edit` | `comment` | `view` | `none`.

> Be precise about what this is: `effectivePermission` is a **resolver that
> reports** the caller's level, intended to drive client UI (what controls to
> show). The row-visibility guarantee for `Files` is still carried by the
> `@scoped` hook layer described above; FileAcls expresses finer
> manager/edit/comment/view intent on top of that group scope.

## Callers bound to a group

A caller is **bound** when `auth.User.GroupBound` is non-empty; its value is
the ltree path of one group. A path is **inside the bound** when it equals the
bound or lies beneath it. A table is **bound-safe** when it is `@scoped` and not
`@personal`.

Bound callers are limited in three places:

1. Permission check: `Authorize` denies a bound caller before any rule is
   resolved when the resource is not bound-safe for the action, or when
   `TargetPath` is set and is not inside the bound. `webapps`,
   `webappversions` and `webappfiles` are bound-safe only for `read` and
   `subscribe`; every other resource is denied for every action.
2. Visible groups: `groupResolver` cuts the caller's `GroupSet` to the bound.
3. Root fields: a bound caller may select only the root fields generated for a
   bound-safe table; any other root field is refused with code
   `NOT_AVAILABLE_TO_APP` and no part of the operation runs.

The limit fails closed: a resource, group or root field that was not considered
denies a bound caller. A denial caused by the bound is audited like any other
denial, and its message says the caller was limited to the bound's path.

## See also

- [Hooks & lifecycle](hooks-and-lifecycle.md) — the phases and ordering these
  checks run in.
- [Auth & identity](auth-and-identity.md) — how the caller's identity and groups
  are established.
- [Philosophy](philosophy.md) — *default-deny and multi-tenant by design*.
</content>
