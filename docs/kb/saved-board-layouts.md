# Saved board layouts

A saved board layout is how one person arranged the lanes of one kanban
board: which values show in which lane, the lane titles, and their order.
It is saved per person and per board, so it follows the person across
machines the way their private [saved tree filters](saved-tree-filters.md)
do. garnish reads and writes it; omni stores the row and never interprets it.

**A layout belongs to one person and nobody else.** There is one per person
per board: no name, no default, no sharing. The server enforces who sees and
who changes a layout; a client never sends "only mine" as a filter, and
cannot widen what it sees by leaving one out or by naming someone else.

## The table

`SavedBoardLayouts` lives in `schema/core-views.dsl`, after the saved tree
filter tables:

| Column | Meaning |
| --- | --- |
| `owner_user_id` | The owner, stamped from the caller on create. Filterable. |
| `scope_key` | Which board this layout belongs to, e.g. `pages.Board/Board1`: the garnish page package and page plus the board's widget id. Filterable. |
| `layout` | The `EncodeKanbanLayout` text (max 16384 characters). Stored, never interpreted by omni. |

Uniqueness is `@unique(owner_user_id, scope_key)`, with `@audit` and
`@timestamps`. The table is **not** `@scoped` and has no group column of
any kind (no `group_id`, no `shared_group_id`): it is shaped like a private
`SavedTreeFilters` row, and the same saved-filter hooks
(`RegisterSavedFilterHooks`, `internal/engine/saved_filters.go`) decide who
sees and changes a row. Both tables go through one implementation; a table
without `shared_group_id` simply has only private rows.

## The contract

```graphql
savedBoardLayouts(filter: {scopeKey: {_eq: $scope}}) { id layout }
createSavedBoardLayouts(input: {scopeKey: $scope, layout: $layout}) { id }
updateSavedBoardLayouts(id: $id, input: {layout: $layout}) { id }
deleteSavedBoardLayouts(id: $id)
```

- **The owner is stamped on create** from the caller's identity. An
  `ownerUserId` in the input naming anyone else is refused
  (`savedboardlayouts: owner_user_id belongs to another user; a layout is
  created by its author`); naming yourself is the same as naming nobody. A
  caller with no user identity is refused
  (`savedboardlayouts: requires an authenticated user`).
- **A person sees, changes and deletes only their own rows.** A list,
  aggregate or grouped count returns the caller's rows and nothing else,
  whatever filter the client sends (`owner_user_id = caller` is ANDed onto
  it). Nobody else can read a row by id, update it or delete it, members of
  the same group, of a group above and curators included: every such path
  answers `savedboardlayouts: not found`, the same words as for a row that
  does not exist. A subscription event reaches only the owner. No user
  identity sees nothing.
- **The owner never changes.** An update naming another `ownerUserId` is
  refused (`savedboardlayouts: a private layout's owner never changes`);
  resending the stored owner is not a change.
- **At most one row per owner and `scopeKey`**: a second create is refused
  by the unique.
- **`layout` is at most 16384 characters**: a longer one is refused on
  create and on update by the check.

A plugin caller is unrestricted, as for
saved tree filters and `@personal` tables. A system administrator signed in
as a person is not: holding `system_admin` grants the table, not other
people's rows, exactly as for private saved tree filters.

## Writing a layout

There is one row per person and board, so a writer **lists first**, then
**updates the row when one exists and creates it when none does**:

```graphql
query ($scope: String!) {
  savedBoardLayouts(filter: {scopeKey: {_eq: $scope}}) { id layout }
}
```

- One row back: `updateSavedBoardLayouts(id: $id, input: {layout: $layout})`.
- None: `createSavedBoardLayouts(input: {scopeKey: $scope, layout: $layout})`.

A create that loses a race with another of the same person's sessions is
refused by the unique; list again and update. Pass the layout text as a
GraphQL variable so the encoding needs no escaping. To forget a board's
arrangement, delete the row.

## Grants an ordinary role needs

The table gate applies before the rules above. For a role's members to keep
board layouts at all, give the role `read`, `write` and `delete` on
`savedboardlayouts` (add `subscribe` for live updates), as for
`savedtreefilters`. The grant may be held in any group: the rules, not the
grant's group, decide which rows each person reaches. After a fresh
bootstrap only `system_admin` holds these (read, write, delete, subscribe).
There is no curator and no `sharedfilters` rule: a layout is never shared.

## The layout text is opaque

`layout` is bytes glimmer wrote with `EncodeKanbanLayout` and reads back
with `DecodeKanbanLayout`. Omni checks only the 16384-character bound. A row
whose text no longer decodes (an older encoding, a hand edit) is the
reader's problem, not omni's.

## Loading it on a running server

The table is new, so loading it is not destructive. A running server must
load the new schema: apply `schema/core-views.dsl` (`POST /schema/apply`
for the `core-views` fragment, see [schema management](schema-management.md)),
or restart a server whose `OMNI_SCHEMA_DIR` holds the new file so boot
adopts it. The bootstrap grants for `system_admin` are seeded at boot, so
after a live apply without a restart, restart once (or grant the role by
hand) before `savedBoardLayouts` answers a system admin; give ordinary roles
the grants above.

## Writing layouts that behave

- Never put an API key or a session token in a layout. It needs neither: it
  is read back with the viewer's token, like every garnish binding.
- A program you generate that talks to omni must sign the user in and use
  their token. It must never embed an API key or this session's token.
