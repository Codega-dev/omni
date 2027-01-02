# Subscriptions & events

omni pushes realtime change notifications over WebSocket. Every mutation fires an
event onto an in-process eventbus; subscribers receive those events as GraphQL
subscription deliveries. There's also **ephemeral pub/sub** — a `publish` mutation
that emits an event with an inline payload and no table behind it, for things like
chat or presence that don't correspond to a row.

The subscription schema is built by `subscriptionFields` in
`internal/engine/schema.go`; the WebSocket transport is
`internal/engine/websocket.go`; the bus is `internal/eventbus/`.

## The endpoints

- **`POST /query`** — queries and mutations (incl. the `publish` mutation).
- **`/subscriptions`** — the WebSocket endpoint speaking **`graphql-transport-ws`**
  (the modern graphql-ws protocol; the legacy `start`/`data` aliases are not
  served). Both are mounted behind the same auth chain (`cmd/omni/main.go`), so the
  bearer identity flows into subscriptions exactly as it does into queries.

## What's generated

For every table `T`, the subscription root gets a `<plural>Events` field, plus one
global `events` field (`subscriptionFields`):

| Subscription | Args | Yields |
|--------------|------|--------|
| `<plural>Events` | `filter: EventFilter` | `Event` — events for table `T` |
| `events` | `types: [String!]` | `Event` — events fanned in from many tables / channels |

Both yield the shared `Event` type:

```graphql
type Event {
  eventType: String      # "users.inserted", "sales.updated", or an ephemeral type
  resourceType: String   # table name, or an ephemeral channel name
  resourceID: String
  actorUserID: String
  groupID: String
  occurredAt: DateTime
  payload: JSON          # ephemeral events only; null for table mutation events
}
```

For a table mutation, the event carries **metadata only** — `payload` is null and
the subscriber refetches the row it cares about. For an ephemeral event, the data
is inline in `payload` and there is no row to refetch (`eventbus.Event` in
`internal/eventbus/event.go`).

## What events fire

A successful create / update / delete mutation publishes exactly one
`<resource>.<action>` on the bus, where action is `inserted`, `updated`, or
`deleted` (`publishTableEvent` in `schema.go`; for example `users.inserted`,
`folders.updated`, `sales.deleted`). Every table kind — plain, series, file,
`@personal`, ticket anchor — goes through the same publisher, so the shape never
depends on the table. Bulk create fires one event per inserted row. The event
stamps the actor from the authenticated identity; `resourceID` is always the
mutated row's id, and `groupID` (and the owner on a `@personal` table) is
carried on every action, including delete — the resolver reads the row before
removing it so a subscriber can still tell whose row went away.

Three other publishers add events of their own: a typed ticket write also fires
the kind channel (`bugs.updated` beside `tickets.updated`), the audit trail
announces each trail row as `auditevents.inserted` (see
[Audit trail](audit-trail.md)), and comment-mention sync publishes
`ticketcommentmentions.inserted` / `ticketcommentmentions.deleted` for the
mention rows it writes. The trail never speaks for the table it
recorded, and a permission denial produces a trail event only.

## Subscribing to a table

The protocol exchange a client runs over the socket
(`startSubscription` in `websocket.go`, mirrored by garnish's
`pumpSubscriptionConn`):

1. Client → `{"type":"connection_init","payload":{"Authorization":"Bearer <token>"}}`
2. Server → `{"type":"connection_ack"}`
3. Client → `{"type":"subscribe","id":"1","payload":{"query":"subscription { … }"}}`
4. Server → `{"type":"next","id":"1","payload":{"data":{…}}}` per event
5. Either side → `{"type":"complete","id":"1"}` to end; `ping`/`pong` keep-alive.

The subscription operation itself:

```graphql
subscription {
  usersEvents {
    eventType
    resourceType
    resourceID
    actorUserID
    occurredAt
  }
}
```

A delivered frame's `payload`:

```json
{
  "data": {
    "usersEvents": {
      "eventType": "users.inserted",
      "resourceType": "users",
      "resourceID": "8b1d2c4a-…",
      "actorUserID": "f12a…",
      "occurredAt": "2026-06-20T10:15:00Z"
    }
  }
}
```

### Filtering events

`<plural>Events` takes an optional `EventFilter` — every field is a list, an event
matches a field when its value is in the list (or the list is omitted), and fields
combine with AND (`eventFilter.matches` in `schema.go`). Subscribe to deletions in
one group only:

```graphql
subscription {
  filesEvents(filter: { eventType: ["files.deleted"], groupID: ["1f3e…"] }) {
    eventType
    resourceID
    groupID
  }
}
```

## The global `events` subscription

`events(types: [String!])` fans many sources into one socket. Omit `types` (or pass
an empty list) and it subscribes to **every** table; pass a list and it subscribes
to exactly those — table types resolved against the schema, and any entry that
matches no table is taken as an **ephemeral channel** name
(`authorizeSubjects` in `channels.go`). This is what a plugin uses when it watches
several tables: one connection, one reconnect loop.

Every subject passes its own gate before the stream opens: a table its
`BeforeSubscribe` hooks (the permission engine's `subscribe` check), a channel its
declared access (below). **One refusal refuses the whole subscription** — a
subscriber told "everything" must be allowed everything, so omit `types` only
when the caller may subscribe to every table; otherwise list what it needs. An
anonymous socket is refused: this field is not a way to watch tables without a
grant.

```graphql
subscription {
  events(types: ["files", "sales", "chat.room42"]) {
    eventType
    resourceType
    payload
  }
}
```

`files` and `sales` resolve to those tables' mutation events; `chat.room42` is an
ephemeral channel fed by the `publish` mutation below.

## Ephemeral pub/sub: publish without a row

The `publish` mutation emits an event straight onto the in-process bus with no
table, no row, and no persistence (`publishField` in `schema.go`). Subscribers on a
matching `events(types: […])` receive it with the data in `payload`. It's
fire-and-forget: it returns `true` once delivered to live subscribers (zero
subscribers is not an error).

**Every channel is configured by a `channel` block in the schema**, and a channel
no block declares is refused on both ends — publish and subscribe alike
(`authorizeChannel` in `channels.go`). The block names the channel, or a family
by prefix (`chat.*`), and its `access` line says who may use it:

| `access` | Publish | Subscribe |
|---|---|---|
| `open` | any authenticated caller | any authenticated caller |
| `granted` (default) | `write` on `channel:<name>` | `subscribe` on `channel:<name>` |
| `scoped` | `write` on `channel:<name>` that reaches the `groupID` the event names | `subscribe` on `channel:<name>`; each event reaches only subscribers whose grant reaches its group |

On a `scoped` channel a grant reaches the group it is held in and every group beneath, as for
a write to a row: somebody who may write in one group and is only a member of another writes
in the first alone. A live subscription notices a change within ten seconds.

The grant resource is the declared name, pattern included (`channel:chat.*`), so
one grant covers the family. Plugins declare their channels in their schema
fragment and are granted both actions on approval; a human role gets its grants
through the rule editor or a plugin's role template (the wiki plugin's
templates carry `subscribe channel:wiki.changed`). See
[Schema DSL](schema-dsl.md#channel-blocks) for the block grammar.

When several declared names fit, the longest decides alone: with `doc.*` and
`doc.wiki.*`, a grant on `channel:doc.*` does not reach `doc.wiki.a`. Names are
compared without case and otherwise as they are, so `doc.%77iki.a` is no
`doc.wiki.` name. A subscription hears exactly the names in its `types`: naming a
pattern listens to the channel spelled that way and to no other.

A refused subscribe answers at once with an `error` frame for that subscription
(`not authorized to subscribe channel:doc.*`), and the socket stays open for others.
A refused `publish` is a GraphQL error.

### Editing a document together

garnish's collaborative editor publishes what people type on `doc.<document>`.
Whoever may listen reads it, and whoever may publish types along, so:

- The wiki's pages are `doc.wiki.<draft>/<page>`, declared by the wiki plugin and
  granted to its editors and publishers
  ([wiki](plugins/wiki/wiki.md#editing-a-page-together)).
- Every other document is `doc.*` (`schema/core-collab.dsl`), granted to **no role**.
  Until an operator does, each person edits alone. To turn it on, give a role both
  grants:

  ```graphql
  mutation($role: UUID!) {
    listen: createRolePermissions(input: {groupRoleId: $role, action: "subscribe", resource: "channel:doc.*", effect: "allow"}) { id }
    type: createRolePermissions(input: {groupRoleId: $role, action: "write", resource: "channel:doc.*", effect: "allow"}) { id }
  }
  ```

  The names can be guessed and carry no group, so everybody with that role can follow
  and change every such document while somebody edits it, whether or not they may open
  the file. Give it only to people who may see them all.

```graphql
mutation {
  publish(
    type: "chat.room42"
    payload: { from: "ada", text: "ready when you are" }
    groupID: "1f3e…"
    recipientID: "user-uuid…"
  )
}
```

```json
{ "data": { "publish": true } }
```

`type` is required (it's both the `eventType` and the `resourceType` on the wire);
`payload` is arbitrary `JSON`; `groupID` is optional.

### Addressed publish: per-user delivery

`recipientID` is optional: when set, the event carries it as `owner_id`
and reaches only that user's live subscriptions — per-user ephemeral
delivery, mirroring the `@personal` table-row check
(`personalEventVisible` in `schema.go`). A channel event without a
recipient behaves exactly as before.

Who may address: anyone authorized to publish on the channel. Addressing
needs no separate grant and no new access mode — an addressed publish is
authorized exactly like an unaddressed publish on the same channel
(undeclared is refused, `open` needs an authenticated caller, `granted`
needs a `write` grant on `channel:<name>`, `scoped` additionally needs
the publisher's `groupID`). Delivery then narrows to the named
recipient's subscriptions on top of the existing gates: a `scoped`
channel still confines each event to subscribers who can see its group,
and a non-owner's subscription never receives another user's addressed
event. The recipient is stamped server-side from the publish argument
into `owner_id` — never trusted as an actor, and no `actor` argument is
accepted from the client; the actor still comes from the verified
identity (`PublishLocal` in `eventbus/event.go`). A plugin addresses
from what it verified server-side (the chat plugin addresses each turn's
deltas to the session owner its handler checked), never from a
client-supplied user id.

Fire-and-forget limits: an addressed event, like any channel event, has
no table, no row, and no persistence. It reaches only live subscribers —
`publish` returns `true` once delivered, and zero subscribers (or an
offline recipient) is not an error and leaves nothing to replay. A
client that needs history subscribes to the underlying rows instead: the
chat client refetches the `ChatMessages` row on every event, channel or
row, so a missed delta is reconciled from the transcript truth.

### curl

```sh
curl -s https://omni.example.com/query \
  -H "Authorization: Bearer $OMNI_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "query": "mutation($p: JSON) { publish(type: \"chat.room42\", payload: $p) }",
    "variables": { "p": { "from": "ada", "text": "ready when you are" } }
  }'
```

A subscriber on `events(types: ["chat.room42"])` then receives:

```json
{
  "data": {
    "events": {
      "eventType": "chat.room42",
      "resourceType": "chat.room42",
      "payload": { "from": "ada", "text": "ready when you are" }
    }
  }
}
```

Because ephemeral delivery is in-process (`PublishLocal`, no `pg_notify` hop), it
reaches subscribers on the same process — which is the whole deployment in the
single-instance appliance model.

## Subscriptions respect scoping

A subscription is not a way around access control. `<plural>Events` and every
table named by `events` run the `BeforeSubscribe` hooks before opening the stream
(`RunBeforeSubscribe` in `schema.go` / `hooks.go`) — the permission engine's
`subscribe` check, so an unauthenticated socket gets nothing from any table that
needs a grant.

Delivery is then gated per event (`eventGate` in `channels.go`): a `@personal`
row reaches only its owner, and **an event of a `@scoped` table reaches only
subscribers whose visible groups include the row's `groupID`** — the same
default-deny boundary that governs queries and mutations, enforced on the stream.
A saved filter or board layout instead reaches whoever may see the row
before or after the change (see [Saved tree filters](saved-tree-filters.md)).
An event of a scoped table that names no group cannot be placed and is dropped.
The subscriber's group set is resolved when the first event arrives and
re-resolved every ten seconds (`groupGateTTL`), so a membership change reaches a
live subscription within that window without a database read per event. A
`scoped` channel's events are confined the same way, by the `groupID` the
publisher named. See [Permissions & scoping](permissions-and-scoping.md).

A refused subscribe is checked once, when the stream opens; a grant revoked
later ends a live stream only when the socket reconnects.

## How garnish subscribes

garnish doesn't poll. A bound data source runs `gqlsource.Source.Watch`
(`app/server/gqlsource/subscribe.go`) in a background goroutine: it derives the
WebSocket URL by rewriting the `/query` endpoint to `/subscriptions`
(`wsEndpoint`), dials it with `Authorization: Bearer <key>`, runs the
`connection_init` → `connection_ack` → `subscribe` handshake, and on each `next`
frame republishes a coarse "reload" to the widget — which re-pages from the top.
The loop reconnects after any drop (`watchSubscription`), so a hot-reload or a brief
network blip self-heals. Chart sources use the same transport against a
`<series>Events` subscription so a live series insert refetches the visible window.

The subscription query garnish sends is minimal — it only needs to know *that*
something changed, then it refetches through the normal query path:

```graphql
subscription { usersEvents { eventType } }
```

## See also

- [Mutations](mutations.md) — the create/update/delete operations whose events fire here.
- [Permissions & scoping](permissions-and-scoping.md) — why a subscription only delivers your groups' events.
- [Plugins](plugins.md) — plugins subscribe to `events(types: […])` and register reverse-RPC handlers over the same socket.
- [Aggregates & series](aggregates-and-series.md) — `<series>Events` drives live chart refresh.
