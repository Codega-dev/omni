# Saved tree filters

A saved tree filter is a named filter for one bound table, so it follows a
person across machines. garnish shows the filters in the Tree's saved-filter
picker; omni stores the rows and never interprets them. Do not confuse this
with [saved views](saved-views.md): saved views are AI-written screens, a
different concept on a different table.

**A private filter belongs to a person. A shared filter belongs to a group.**
The server enforces who sees and who changes a filter; a client never has to
send "only mine" as a filter, and cannot widen what it sees by leaving one out.

## The two tables

Both live in `schema/core-views.dsl`, next to `SavedViews`.

`SavedTreeFilters` holds the filters:

| Column | Meaning |
| --- | --- |
| `owner_user_id` | The author, stamped from the caller on create. |
| `shared_group_id` | Null: private to the author. Set: shared with that group and every group beneath it. |
| `scope_key` | Which table this filter belongs to, e.g. `pages.Tickets/Tree1`: the garnish page package and page plus the Tree's widget id. |
| `name` | How the filter is addressed; unique per author and scope. Listed in name order. |
| `query` | The `EncodeTreeQuery` text (max 16 KiB). Stored, never interpreted by omni. |

Uniqueness is `@unique(owner_user_id, scope_key, name)`, with `@audit` and
`@timestamps`. The table is **not** `@scoped` and has no `group_id`: the
saved-filter hooks (`RegisterSavedFilterHooks`,
`internal/engine/saved_filters.go`) decide who sees and changes a row.

`SavedTreeFilterDefaults` holds each person's default filter per table:

| Column | Meaning |
| --- | --- |
| `user_id` | Whose default this is; `@personal` keys on it and stamps it on create. |
| `scope_key` | Which table the default applies to. |
| `filter_id` | The `SavedTreeFilters` row to apply. **No foreign key** (see below). |

Uniqueness is `@unique(user_id, scope_key)` — one default per person and
table — with `@timestamps` and `@personal(user_id)`.

## Who sees a filter

A filter is visible to:

- its **author**, always;
- for a shared filter, every member of the group it is shared with, of
  **every group beneath** that group, and of every group above it.

No user identity sees nothing. A plugin caller is
unrestricted, as for `@personal` tables. The rule applies on every read
path, the way the [`TicketComments` audience filter](permissions-and-scoping.md#ticketcomments-audience-filter)
does: lists, aggregates and grouped counts are narrowed (`owner_user_id =
caller OR shared_group_id IN (the caller's Visible and Ancestors groups)`,
ANDed onto whatever filter the client sent); a by-id read, a relation hop or a
prefetch of a hidden row answers `savedtreefilters: not found`; and a
subscription event reaches whoever may see the row before or after the
change. A member who loses sight of a filter (unshare, move, hand-on of
a private-to-be row) gets the update event carrying only metadata and
the group they already knew. Their refetch returns nothing, so the
client drops the filter.

### The reach direction, and why it is not `@scoped`

```
                root
               /    \
            acme    globex
           /    \
   acme.sales  acme.support
```

A filter shared at `acme` reaches a member of `acme`, of `acme.sales` and of
`acme.support` (and of `root`), never a member of `globex`. A filter shared
at `acme.sales` reaches `acme.sales`, `acme` and `root`, never
`acme.support`.

That is the direction **grants** travel — a role on `acme` reaches
`acme.sales` — and the opposite of `@scoped` rows, where a membership in
`acme.sales` sees neither its parent's nor its sibling's rows (see
[the two gates](permissions-and-scoping.md#the-two-gates-read-the-tree-in-opposite-directions)).
A shared filter is something *offered* at a group for everyone working
beneath it, so a team sees what its department shares. To answer it, the
group resolver returns `GroupSet.Ancestors` (every group strictly above each
of the caller's memberships) beside `Direct` and `Visible`; `@scoped`
enforcement never reads `Ancestors`.

## Sharing

Sharing is open and changes no data: anyone may share **their own** filter
into a group in their Visible set — a group they belong to, or one beneath a
group they belong to. A member of `acme.sales` may share at `acme.sales` but
not at `acme`. A share into any other group is refused with the same words
whether or not the group exists.

Share on create or on update by setting `sharedGroupId`. To make a filter
private again, send the nil UUID `00000000-0000-0000-0000-000000000000` as
`sharedGroupId`: omni stores it as null. (The GraphQL library this server
runs cannot carry an explicit `null` to a resolver — a `null` literal is a
syntax error and a null variable is dropped — so the nil UUID is how a
client says "no group" for this one column. Omitting `sharedGroupId` leaves
it unchanged.)

## Who changes a filter

On top of the ordinary table gate (the caller still needs `write` or
`delete` on `savedtreefilters`), the hooks read the stored row first:

| Row | Author | Curator of its group (not the author) | Anyone else who sees it | Anyone who does not |
| --- | --- | --- | --- | --- |
| private | change, delete | not found | — | not found |
| shared | change, delete | change, delete | refused: "only the author or a curator of *group* may change a shared filter" | not found |

And per column:

- **`owner_user_id` on create** is the caller; a different value is refused.
- **`shared_group_id`**: the author may share, move it to any group in their
  Visible set, or unshare. A curator who is not the author may only unshare
  (the filter becomes private to its author again), never move it.
- **`owner_user_id` on update**: only a curator, and only on a shared row —
  handing a shared filter on when its author leaves. A private filter's owner
  never changes.
- A value equal to the stored one is not a change, so a client may send every
  field on every update.

The update is a compare-and-set on the owner and shared group the rules
judged. A concurrent move, unshare or hand-on makes the write apply
nothing. The caller gets the refusal a fresh check gives.

A plugin caller is unrestricted.

## Curators

A curator of group G is a caller for whom the permission engine allows
`write` on the pseudo-resource **`sharedfilters`** at G's path — exactly as
`write` on `schema` gates a group's fragment. The grant reaches G when it is
held in G, in a group above G, or in the root `system` group; so a curator of
`acme` also curates `acme.sales` and `acme.support`. `sharedfilters` is not a
table and adds no action: it is a resource name used with `write`.

After a fresh bootstrap, `system_admin` (in the root group) holds it, so a
system admin curates every group. To make someone a curator of `acme`, give
a role this rule and give the person a membership with that role in `acme`
(or above it):

```graphql
mutation {
  createRolePermissions(input: {
    groupRoleId: "<the role's id>"
    resource: "sharedfilters"
    action: "write"
    effect: "allow"
  }) { id }
}
```

## The default pointer

"My default filter for this table" is a `SavedTreeFilterDefaults` row each
person owns, so a person can make someone else's shared filter their default
without touching it. There is no group-wide default yet, and no per-filter
share list.

`filter_id` has **no foreign key, on purpose**: a filter may be deleted or
unshared while someone points at it, and neither may be blocked by, or fail
because of, another person's pointer. A reader ignores a pointer to a filter
it cannot see (it reads the pointer, then the filter; a hidden or missing
filter means "no default").

## Using it

List the caller's visible filters for a table, and their default:

```graphql
query ($scope: String!) {
  savedTreeFilters(filter: {scopeKey: {_eq: $scope}}, orderBy: [{field: NAME, direction: ASC}])
    { id name query ownerUserId sharedGroupId }
  savedTreeFilterDefaults(filter: {scopeKey: {_eq: $scope}}) { id filterId }
}
```

Write them:

```graphql
createSavedTreeFilters(input: {scopeKey: $scope, name: $name, query: $query, sharedGroupId: $group}) { id }
updateSavedTreeFilters(id: $id, input: {name: $name, query: $query, sharedGroupId: $group}) { id }
deleteSavedTreeFilters(id: $id)

createSavedTreeFilterDefaults(input: {scopeKey: $scope, filterId: $filter}) { id }
updateSavedTreeFilterDefaults(id: $id, input: {filterId: $filter}) { id }
deleteSavedTreeFilterDefaults(id: $id)
```

The owner and `userId` are stamped from the token. Pass the query text as a
GraphQL variable when it is long, so the encoding needs no escaping. A second
default for the same scope is refused by the unique: update the existing
pointer instead.

Two root fields drive the client UI the way `effectivePermission` does:

- **`viewer { id kind name }`** — who the caller is: `id` and `kind` from the
  token, `name` from `Users` (null when the account has none). Null for a
  caller with no user identity (the operator token, an unauthenticated
  request). It needs no grant.
- **`savedTreeFilterAccess { groups { id name canShare canCurate } }`** — one
  entry per group in the caller's Visible or Ancestors set (every group whose
  shared filters the caller sees), ordered by path. `canShare` is "may share
  into this group" and `canCurate` is "is a curator here"; they are computed
  by the same two functions the write hooks call (`SavedFilterCanShare`,
  `SavedFilterIsCurator`), so the report and the enforcement cannot drift. It
  grants nothing, and it needs no `read` grant on `groups`, because the
  "Visible to" picker has to name the caller's own groups and the groups
  above them; it names no other group. Empty without a user identity.

## Grants an ordinary role needs

The table gate still applies before any of the rules above. For a role's
members to use saved filters at all, give the role `read`, `write` and
`delete` on **both** `savedtreefilters` and `savedtreefilterdefaults` (add
`subscribe` for live updates). The grant may be held in any group: the
saved-filter rules, not the grant's group, decide which rows each person
reaches. After a fresh bootstrap only `system_admin` holds these.

## The query text is opaque

`query` is bytes garnish wrote with `EncodeTreeQuery` and reads back with
`DecodeTreeQuery`. Omni checks only the 16 KiB length bound. A row whose text
no longer decodes (an older encoding, a hand edit) is the reader's problem:
garnish skips it when listing rather than failing the whole list.

## Upgrading from the group-scoped shape

Earlier the table was `@scoped` with a required `group_id` and an
`is_default` column. Loading the new schema drops both columns, which is
destructive: a running server must load the new schema (a restart alone
does not reload it), and until it does, creates fail on the old NOT NULL
`group_id`. Existing filters stay, with a null `shared_group_id`, so each is
private to its author. Existing default marks are lost; each person picks
their default again, now as a `SavedTreeFilterDefaults` pointer.

## Writing filters that behave

- Write for the person who will open them, and reference only tables they can read.
- Never put an API key or a session token in a filter. A filter needs neither:
  it is read back with the viewer's token, like every garnish binding.
- A program you generate that talks to omni must sign the user in and use their
  token. It must never embed an API key or this session's token.
