# Integrating with omni

omni is a data plane you reach over HTTP. garnish — the primary consumer — never
imports an omni Go package; it talks to the running server entirely through three
HTTP surfaces, and so can any other client:

- **`POST /query`** — GraphQL queries and mutations.
- **`/subscriptions`** (WebSocket) — live subscriptions.
- **`/schema/{plan,apply,describe,dsl}`** — schema discovery and operator-only schema
  changes (see [Schema management](schema-management.md)).

This page shows the patterns garnish uses, with the Go forms it ships and the
equivalent `curl`. Everything authenticates with a bearer token in the
`Authorization` header.

## Authentication

Every request carries `Authorization: Bearer <token>`. There are two kinds of token:

- **An API key** — minted with `omni apikey ...`, used for data-plane traffic
  (`/query`, `/subscriptions`). This is the `DataToken` a client app holds.
- **A session JWT** — minted by the SSO login, used by browser and desktop
  sessions. Operators use their own credential (an API key or JWT) for the
  mutating schema routes. See [Auth & identity](auth-and-identity.md).

The server's auth middleware resolves the bearer to a user, attaches their group
memberships, and enforces `@scoped` access — so a client sees only what its identity
is allowed to. A bad or missing key gets `401`.

## Running queries and mutations against /query

`/query` is a standard GraphQL-over-HTTP endpoint: POST
`{"query": "...", "variables": {...}}`, get back `{"data": ..., "errors": [...]}`.

```sh
curl -sS -X POST http://localhost:8080/query \
  -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"query":"query($limit:Int!){ notes(limit:$limit){ id title } }","variables":{"limit":20}}'
```

### The Go form (garnish gql client)

garnish wraps this in a thin typed client (`app/server/gql`). A `Client` holds the
endpoint and API key; operations are typed values that own their document and
variables, and `Run[Res]` decodes into a typed result:

```go
client := gql.New(endpoint, apiKey)   // endpoint = ".../query"

result, err := gql.Run[NotesResult](ctx, client, NotesQuery{Limit: 20})
```

Under the hood `Run` POSTs `{"query": op.GraphQL(), "variables": op.Vars()}` with
`Authorization: Bearer <apiKey>` and unmarshals `data` into `Res`. A non-empty
`errors` array becomes a `*GraphQLError`; a transport failure a `*TransportError`.
Mutations go through the same path — there's no separate method.

## The gqlsource pattern (paged feeds + live updates)

A built app's tables, trees, and lists don't issue one-shot queries — they bind to a
**data source** that pages a Relay-style query, runs CRUD mutations, and subscribes to
live changes. That's `app/server/gqlsource.Source`, an `inputs.DataSource`:

```go
src := gqlsource.New(gqlsource.Config{
    Endpoint: endpoint,          // ".../query"
    APIKey:   apiKey,
    Query:    "notes",           // the list-query field
    Fields:   []gqlsource.Field{{Name: "id"}, {Name: "title"}},
    PageSize: 50,
})

go src.Watch(ctx)               // live updates over the WebSocket
page, err := src.Page(ctx, ...) // a page of rows
id, err := src.Create(ctx, map[string]any{"title": "Hello"})
```

`Source` builds the query text itself from the `Query` field name and `Fields`,
producing `notes(filter:{...}, orderBy:[...], limit:$limit, offset:$offset){ ... }`,
and derives the CRUD mutations (`createNotes` / `updateNotes` / `deleteNotes`) the
same way. It POSTs to the same `/query` endpoint with the same bearer header, and
treats a `401` specially — surfacing a typed `AuthError` so the app can re-authenticate.

## Subscriptions over /subscriptions

Subscriptions run on a separate WebSocket endpoint using the `graphql-transport-ws`
protocol. `gqlsource.Source.Watch` derives the URL from the query endpoint —
`http→ws`, `https→wss`, and **path `/query` → `/subscriptions`** — so a client
configured with one endpoint gets both. It:

1. Dials `ws://host:8080/subscriptions` offering subprotocol `graphql-transport-ws`,
   sending `Authorization: Bearer <apiKey>` on the upgrade request.
2. Sends `connection_init` (the API key is also carried in its payload), waits for
   `connection_ack`.
3. Sends `subscribe` with `{"query": "subscription { notesEvents { eventType } }"}`.
4. On each `next` event, publishes a coarse reload so the bound widget re-pages from
   the top; answers `ping` with `pong`; re-dials after 3s on any drop until the
   context is cancelled.

The `<table>Events` subscription field is generated for every table — see
[Hooks & lifecycle](hooks-and-lifecycle.md) and the eventbus.

## Schema discovery and the plan/apply flow

A client that designs schemas (garnish) drives the `/schema/*` routes through a
dedicated client (`app/server/schemaadmin`), separate from the data-plane client
because it targets the server **origin** (not the `/query` path) and uses the
operator's own credential:

```go
admin, err := schemaadmin.New(serverURL, operatorAPIKey) // keeps scheme://host only

plan, err := admin.Plan(ctx, dsl)                 // POST /schema/plan  — diff, runs nothing
res, err  := admin.Apply(ctx, dsl, allowDestructive) // POST /schema/apply — run + record + reload
desc, err := admin.Describe(ctx, dsl)             // POST /schema/describe — DSL → JSON
cur, err  := admin.CurrentDSL(ctx)                // GET  /schema/dsl — DSL in force
```

The plan/apply result mirrors the server's response — `Steps` (each
`{description, sql, destructive}`), `Destructive`, `NoOp`, and for apply
`Reloaded` / `ReloadRequired` / `ReloadError`. A destructive `Apply` with
`allowDestructive=false` returns **423 Locked**, which the client surfaces as a
"turn on allow destructive" error so the designer can prompt.

For **schema discovery** a client doesn't need the admin token: `Describe` turns a
DSL into a structural JSON view (tables, fields, types, FKs, enum values, filter/sort
flags) without importing any omni package, and `GET /schema/dsl` (on the normal
authenticated chain) returns the DSL currently in force so a client can learn what
the server offers. The full request/response shapes and `curl` examples are in
[Schema management](schema-management.md).

## AI clients speak MCP

`POST /mcp` serves the Model Context Protocol over the same auth chain as `/query`: schema
read/plan/apply, query, mutate and the DSL reference, for Claude Code and other MCP
clients. See [MCP](mcp.md). mci's MCP is a separate dev surface, never forwarded here.

## Plugins reach omni too

Plugins are clients of a different kind: they connect over a reverse-RPC channel and
the server hands them the caller's identity, group memberships, and quota. A plugin
process reads its endpoint (`OMNI_ENDPOINT`) from its own ini and gets its key from
`plugin.Connect`, not from the environment. See
[Plugins](plugins.md).

## See also

- [Schema management](schema-management.md) — the plan/apply/describe endpoints in full.
- [Queries & filtering](queries-and-filtering.md) — the query shape `/query` serves.
- [Mutations](mutations.md) — the create/update/delete mutations gqlsource drives.
- [Auth & identity](auth-and-identity.md) — API keys and operators.
- [MCP](mcp.md) — the endpoint AI clients connect to.
- [Configuration](configuration.md) — `OMNI_ENDPOINT`, plugin identity.
