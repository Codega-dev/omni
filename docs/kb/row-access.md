# Row access: `_access`

Every row type carries one extra field, `_access: RowAccess!`, next to its
columns. It is not a column: it appears in no input type, filter, sort,
aggregate or search. It answers, for the caller of the request, what that
caller may change on *this row as it is stored now*.

```graphql
type RowAccess {
  writable: [String!]!
  delete: Boolean!
  moves: [ID!]!
}
```

- **`writable`** lists the fields of the row's update input type, by their
  GraphQL names, that the caller may change on this row. A field is listed
  exactly when an update of that one field to a different valid value would
  be allowed: the action its column needs (`TicketColumnActions` for a
  ticket table, `write` otherwise) is granted at the row's group, with rule
  conditions judged against the stored row; the row is in the caller's
  Visible set; and no hook refuses that column for this caller on this row
  (the `@personal` owner column, a server-written column, a column of an
  external comment that may not change). `stateId` is listed exactly when
  `moves` is not empty.
- **`delete`** is true exactly when a delete of the row by this caller
  would be allowed.
- **`moves`** lists the ids of the workflow states this caller may move
  this ticket to now: the targets for which an update of `stateId` would
  pass every rule of `checkTicketUpdate` (same workflow, an edge from the
  current state, the caller admitted by the edge's roles, the guard
  passing, no trap) and the `transition` permission. For a row that is not
  a ticket it is empty.

## The answer is for the row as stored

`_access` reads the row as stored. A change to the row can change the
answer: a conditional rule that holds for one stored row and fails for
another, a state move that opens or closes an edge, a group move that
changes which grant reaches the row. Re-read the row to re-read its
`_access`.

## Computed by the write path's own decisions

`_access` runs the write path's own decision functions — the same
functions the write hooks run, split from the recording around them. The
write path records a denial (an audit row, a denied `TicketLog` row);
`_access` only asks, so computing it writes no audit row and no
`TicketLog` row, takes no lock and changes nothing. The report and the
enforcement cannot drift: they are the same decision.

Each of the three fields is computed only when the query selects it, and
within one request the caller's resolved rules and role lookups are
reused across rows of the same resource, action and group, so a list of
rows of one group selecting `writable` and `delete` costs a number of
permission and membership queries that does not grow with the rows when
no rule is conditional. `moves` asks the move rules only about the states
a transition runs to from the row's state: the edges out of a state are
read once per request, a row whose state has no edge out costs no read,
and any other row costs one read of the stored row plus what the move
rules and a guard read for each of those edges. The cost of `moves` for a
row therefore follows the edges out of its state and never the number of
workflow states.

The per-request state behind that reuse — the decision cache and the
group memo — is installed once per GraphQL document on the request's
context and reached only through it, so sibling rows of one document
share it and two separate requests never do. A `_access` field resolved
with no state installed falls back to a fresh state for that row alone:
correct, just not shared.

Everywhere a row type is returned the field answers for the caller of
that request: queries, relation and inverse fields, and the rows
mutations return. Subscription payloads carry row types, but the payload
path cannot resolve a field per subscriber, so `_access` is left out of
subscription payloads: selecting it there is a clear error. Subscribers
re-read the row to ask what they may change on it.

## What it does not cover

- **Creating a row.** `_access` answers for a row that exists. There is no
  answer for a row that does not exist yet.
- **Reading or hiding a column.** `_access` says what may be changed,
  not what may be read. Row visibility and column hiding are the
  `@scoped`, `@personal` and identity rules, not this field.
- **Handlers and channels.** `_access` is about rows. Handler invocation
  and channel publish/subscribe keep their own gates.
- **`canPerform`.** The root `canPerform` question (no group, no row) is
  unchanged; `_access` is the per-row answer it never was.
