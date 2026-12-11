# User tables

How a group's people get tables of their own, and the rules that keep
those tables tenant-safe. Read this before letting anyone outside the
operator role declare schema.

## The one paradigm

A non-operator may apply to a fragment their group owns — and to nothing
else. Everything else on this page is that sentence worked out: what a
group owns, what it may declare, and how a role earns the ability.

## The group's handle

A group's namespace is its **handle**: `Groups.handle`, unique, lowercase
letters and digits, starting with a letter, 2-24 characters, no
underscore (`acme`, `ops2`). A group admin sets it through the ordinary
`Groups` update mutation; a garnish picker is a follow-up. A handle that
fails the shape, or that equals a core table (lowercased), a plugin
name, another group's handle or a fragment's name, is refused, and the
refusal names what reserves it. Once set, the handle cannot change (or
be cleared) while a fragment owned by the group exists: the fragment is
named for it and its tables carry it as a prefix. Setting the first
handle is always allowed, which is how a group whose fragment predates
handles (still named `group:<uuid>`) recovers: its next apply under the
handle moves that fragment to the handle's name.

A group with no handle cannot apply: the refusal names the column to
set (`Groups.handle`).

## What a group may and may not declare

A group fragment is **named for the group's handle** (`acme`), so
`POST /schema/plan|apply {fragment: "acme"}`. The first apply creates it
with its owner columns (`owner_kind = group`, `owner_id` the group's
uuid). A request naming `group:<uuid>` is refused with a message that
fragments are named by handle. The fragment holds user tables:

- only `table` blocks, plus `rename` blocks for the fragment's own
  tables — no `ticket`, `series`, or `file`;
- every table carries `@scoped` (with its `group_id ->Groups.id`), so
  rows stay isolated by membership exactly like every other scoped
  table;
- foreign keys point at tables in the same fragment or at core tables
  (`Users`, `Groups`, …) — never into a plugin fragment, never into
  another group's fragment;
- every `table` and `rename` block is named `<handle>_<Table>`
  (rule 5): the handle is exactly the fragment name and `Table` is
  `[A-Z][A-Za-z0-9]*`, no underscore in either part. An unprefixed name
  is refused: `block "Notes" in fragment "acme": tables in a group
  fragment are named <handle>_<Table>, e.g. acme_Notes (rule 5)`. The
  prefix is also what tells a reader the table was declared by a tenant
  rather than shipped with the product (core and packaged plugins keep
  plain names);
- block names stay global: a name core, a packaged plugin or another
  fragment already declares is refused, not namespaced away. With every
  untrusted table prefixed, a collision can only be with core, a
  packaged plugin or the same fragment, and the message names the
  owner.

The lowercase forms need no special handling: `acme_Notes` is the SQL
table `acme_notes`, emits events `acme_notes.inserted`, and is the
permission resource `acme_notes`.

Core and plugin fragments may not reference a group fragment; the
dependency runs from the group toward core, never the reverse. See
[Schema management](schema-management.md#group-fragments) for the exact
checks and their messages.

## How to grant a role the ability

Give the role `write` on the pseudo-resource `schema`, scoped to the
group whose fragment it should alter — through the normal rule editor,
like any other grant. A grant in a group reaches its whole subtree, so
a role holding it in a parent may alter every descendant group's
fragment. Reads need no grant (`GET /schema/dsl` is open to any
authenticated client), and `describe` stays operator-only.

After a successful group-fragment apply the server grants the applying
role `read`, `write`, `delete`, `subscribe` on every table the fragment
declares, and revokes them for tables the fragment no longer declares —
owning the vocabulary and being trusted with it are one decision, as
with plugin approval.

The applying role also receives the same four actions on `savedviews`, the
core table where a group keeps its saved views (glimmer screens an AI client
writes over `mutate`; omni stores the text and never executes it). That grant
is additive only: it is not a table the fragment declares, so no later apply
ever revokes it, and re-applying never duplicates it. Row access stays bound
to the caller's groups by `@scoped`, and `system_admin` holds it from the
generated bootstrap. Other roles get `read` on it through the rule editor, as
they do for a group's tables. Nothing else changes: destructive applies still
need their covering backup (`allowDestructive` is operator-only), and
every apply lands in the audit trail with its fragment and acting user.

## Making a table searchable

Mark the text columns to index with the `searchable` modifier (not `hidden`) on a
`@scoped` table, then have an operator declare a `table` source for it and approve
the search plugin's `read` and `subscribe` grants on the table. Rows are then found
only by direct members of their group. See the `table` driver in
[search](plugins/search/search.md) for the refusals, events and lost-access
behaviour.

## The operator's view

- `GET /schema/fragments` lists every fragment as `{name, kind, owner:
  {kind, id}, dsl, canAlter}` — the screen a group admin works from.
  `groupId` is kept for one release as a copy of `owner.id` when
  `kind = group`.
- `GET /schema/dsl?fragment=<name>` returns one fragment's text for
  textual patching; for a group fragment the name is the handle.
- A group fragment with no disk file is always preserved by the boot
  reconcile; withdrawal stays an explicit apply.
