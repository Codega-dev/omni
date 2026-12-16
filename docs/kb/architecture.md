# Architecture

This is the big picture: how a schema file becomes a running GraphQL API, what
happens to a request once it arrives, and how the schema changes underneath a
live server without a restart. If you only read one thing first, read
[Philosophy](philosophy.md) — *the server stays dumb* is the principle every
piece of this architecture exists to serve.

## The pipeline

omni turns a schema into an API in four moves:

```
schema.dsl  ──parse──▶  IR  ──build──▶  graphql.Schema  ──serve──▶  HTTP / WebSocket
                                              │
                                              ▼
                                          Postgres
```

- **Parse.** `gen/parser` reads the DSL line by line. `lexer.go` tokenizes
  each line — whitespace-separated, except a balanced `(...)` group or a
  `"..."` string stays one token, so `enum(a, b, c)`, `default(now())`, and
  `check(amount > 0)` each parse as a single token. `parser.go` turns those
  tokens into the IR, validating as it goes: every `->Table.field` must
  resolve, foreign-key base types must match their target, each table needs
  exactly one `pk`, names must be unique and unreserved. A bad schema is
  rejected with a `file:line: message`, not served.

- **IR.** `gen/ir` is the parsed, validated representation — plain Go structs,
  no behavior. `ir.Schema` is a map of `TableDef`; each `TableDef` carries its
  ordered `FieldDef` list, its table-level directives, and — for the two
  non-table block kinds — a `Series` or `File` config. The IR is the contract
  everything downstream consumes: the engine, the migration emitter, and the
  bootstrap seeder all read the same `ir.Schema`.

- **Build.** `internal/engine` walks the IR and constructs a
  `graphql.Schema` — object types, filter and order inputs, create/update
  inputs, and resolvers — for every table, identically. A table named `Notes`
  becomes the `notes` and `notesByID` queries, `createNotes` / `updateNotes` /
  `deleteNotes` mutations (plus bulk and aggregate variants), and a
  `notesEvents` subscription. Nothing here is hand-written per table.

- **Serve.** The built schema serves GraphQL over HTTP (`POST /query`) and
  graphql-transport-ws over WebSocket (`/subscriptions`), reading and writing
  Postgres through the engine's `DataSource`.

The same pipeline, fed a different schema, produces a different API with no
code change. That is the point: the engine is domain-agnostic. It knows tables,
fields, relations, scoping, and storage — it knows nothing about what your
tables *mean*.

> The older `gen/pipeline` package generates Atlas migration HCL and the
> bootstrap seeder offline; its doc comments still say "codegen" and
> "codegen-migrate" from the era before schema changes flowed over HTTP. Treat
> that framing as stale — schema management is now an HTTP concern (see
> [Schema management](schema-management.md)), and this KB supersedes the older
> `docs/design.md`.

## The request chain

Every `/query` request runs through a fixed chain, wired outer-to-inner in
`cmd/omni/main.go`. Tracing an actual query — say `{ notes { id title } }`:

1. **Observability** (`obs.HTTPMiddleware`) starts the clock and will record
   the request's status and duration. The pgx pool also carries a query tracer,
   so each SQL round-trip's duration lands in the same registry, surfaced at
   `/metrics`.

2. **Authentication** (`authenticator.Middleware`) reads the `Authorization:
   Bearer …` header and resolves it to a user — an API key hashed and looked up
   in the `apikeys` table, or an SSO-minted JWT verified against the shared
   signing secret. No valid credential, no user on the context.

3. **Rate limit** (`rateLimit`) charges the request's duration against a
   per-user token bucket and, when the user's billing group has a plan, a
   shared per-group one. Limits come from `Plans` (`query_budget_ms`,
   `query_refill_ms_per_sec`; null = server default 60,000 / 20,000 ms, negative
   = unlimited), cached 30s so edits apply without a restart; see
   [Quotas & rate limits](quotas-and-rate-limits.md). WebSocket upgrades bypass it — a long-lived subscription has no
   meaningful per-request cost and the limiter's hard timeout would close the
   socket.

4. **Resolver.** The request reaches `eng.HTTPHandler()`, which decodes the
   `{"query": "...", "variables": {...}}` body and calls `graphql.Do` against
   the currently-loaded schema. The resolver for `notes` is the generated list
   resolver — it accepts `filter`, `orderBy`, `limit`, and `offset` args.

5. **Hooks.** Before the resolver touches the database it runs the engine's
   hooks: built-in hooks (timestamps, validation), the **`@scoped`** hook
   (which calls the `GroupResolver` to restrict the query to the caller's
   groups — default-deny, so an unauthenticated caller sees nothing), and the
   permission hook. Scoping is enforced here, in the hook layer, so no resolver
   path can forget to check. See [Hooks & lifecycle](hooks-and-lifecycle.md).

6. **DataSource → Postgres.** The resolver calls the `DataSource`
   (`NewPgxSource`) to issue the actual SQL through the pgx pool. Relations the
   caller selected are prefetched in one batched lookup per relation to avoid
   N+1, then `after_read` hooks run, and the rows return up the chain.

7. The JSON result encodes back out, observability records the timing, and the
   response is written.

Mutations follow the same chain; the difference is which hooks fire
(`before_create` / `after_create`, etc.) and that a successful mutation may
publish an event onto the eventbus, which `/subscriptions` clients receive.

## Atomic hot-reload

The schema can change while the server runs, and it does so without dropping a
single connection. The mechanism is **build-before-swap** around an
`atomic.Pointer`:

- `Engine` holds its schema in `schema atomic.Pointer[graphql.Schema]`. Every
  `/query` request reads it with a single atomic load; every new WebSocket
  connection reads it on connect.

- `Engine.Reload(newIR)` rebuilds a complete `graphql.Schema` from the new IR
  **first**, under a mutex. Only if the build succeeds does it atomically store
  the new pointer and hand the new schema to the WebSocket handler. A new IR
  that fails to build leaves the live schema serving and returns the error —
  there is never a window where a half-built or failed schema is visible.

- In-flight WebSocket connections keep the schema they connected with and pick
  up the new one when they reconnect; the plugin router and its connected
  plugins are untouched.

`POST /schema/apply` (operator-only, gated by the admin gate — a signed-in
`system_admin`) is what
drives this in production: it runs the DDL through the migration pool, records
a `schema_versions` row, and calls `eng.Reload`. The database is the source of
truth — on boot the server self-migrates to match. See
[Schema management](schema-management.md).

## Package map

| Package | Role |
|---|---|
| `gen/parser` | DSL → IR. Lexer + parser + validation; the only place that understands DSL syntax. |
| `gen/ir` | The intermediate representation: `Schema`, `TableDef`, `FieldDef`, directive structs. Plain data, no behavior. |
| `internal/engine` | Builds the `graphql.Schema` from the IR, owns the `DataSource`, serves HTTP and WebSocket, runs hooks, performs hot-reload. The domain-agnostic core. |
| `internal/auth` | API-key and JWT authentication, the request `Authenticator`, key generation and hashing, the SSO token `Issuer`. |
| `internal/storage` | Pluggable file-storage backends (Backblaze, S3, local disk) behind one adapter interface, driven by `@storage` on `file` blocks. |
| `internal/eventbus` | The NOTIFY-fed hub that fans Postgres events out to subscription resolvers, plus ephemeral pub/sub. |
| `internal/permissions` | The ltree-walking rule engine for role/group permission resolution (allow/deny over the group hierarchy). |
| `plugin/` | The reverse-RPC channel and protocol for out-of-process plugins — behavior the schema can't express. |
| `cmd/omni` | The binary: config loading, pool setup, middleware wiring, route registration, and the `bootstrap` / `apikey` / `signup-rule` subcommands. The auth-table SQL that the generic engine doesn't cover lives here. |

The dependency direction is one-way: `cmd/omni` wires everything together and
supplies the consumer-specific SQL; `internal/engine` depends on `gen/ir` and
the `internal/*` services but knows nothing about `cmd/omni`'s tables. That is
*no leaky abstractions* in package form — the engine builds the same machinery
for any schema, and the things specific to *this* deployment stay at the edges.

## Repository layout

Where the code lives (module `example.com/omni`):

```
cmd/
  omni/          the server binary: config, pool, middleware, routes, auth-table subcommands
  omni-backup/   the backup daemon (pg_dump → Backblaze B2, GFS rotation)
  migrate/       the offline schema migrator CLI
  dev/           the local dev-loop wrapper (up / apply / build / test)
gen/
  parser/        DSL → IR: lexer, parser, validation
  ir/            the intermediate representation (plain data structs)
  migration/     IR → Atlas migration HCL (DDL planning)
  bootstrap/     IR → the bootstrap seeder (roles, system group, base permissions)
  pipeline/      offline glue tying the generators together (older "codegen" framing)
  genfile/       generated-file helpers
internal/
  engine/        the domain-agnostic core: schema build, DataSource, hooks, hot-reload
  auth/          authentication, the Authenticator, key hashing, the JWT Issuer
  permissions/   the RBAC+ABAC rule engine over the group ltree
  storage/       pluggable file-storage adapters
  eventbus/      the NOTIFY-fed hub + ephemeral pub/sub
  schemaops/     schema plan/apply and the schema_versions ledger
  ratelimit/     the per-key (user, billing group) request limiter
  pluginproto/   the plugin wire protocol (identity, quota, envelope)
  audit/         the audit log
  observability/ metrics + tracing
  iniconfig/     ini and secrets-file reader (never touches the environment)
plugin/          the plugin SDK + reverse-RPC client (imported by out-of-process plugins)
platform/        the only package that reads the process environment: OS and service-manager facts
schema/          the DSL schema(s) this deployment serves
generated/       checked-in generator output (Atlas HCL, bootstrap seeder)
configs/         the .ini config files (omni + plugins)
packaging/       RPM spec + systemd units
devops/ scripts/ operations tooling
examples/        example plugins (git, search, wiki, chat)
ltree/           the ltree label/path helpers
omnitable/        the omni-table fenced block parser
```

## Key architectural decisions

The choices below are settled; they're the "why it's built this way" behind the
rest of the docs.

| Decision | Choice | Why |
|---|---|---|
| GraphQL library | `graphql-go/graphql`, schema built at runtime from the IR | No codegen step in the build; the schema can be rebuilt and hot-swapped in place. |
| Database | Postgres via `pgx` / `pgxpool` | One mature engine with ltree, JSONB, NOTIFY, and rich types the DSL maps onto directly. |
| Hierarchies | ltree materialized paths, auto-managed by the engine | Subtree queries and scope checks are index-backed and fall out of the path; see [Relations & hierarchies](relations-and-hierarchies.md). |
| Source of truth | the DSL pre-boot; the live database (recorded in `schema_versions`) after | One authority at a time, so the server can self-migrate to match on boot. |
| Migrations | schema-over-HTTP (`/schema/apply`) + self-migrate on boot; Atlas HCL for DDL planning | No separate migration tool to run in lockstep; see [Schema management](schema-management.md). |
| Transport | HTTP for query/mutation, graphql-transport-ws for subscriptions | Standard, cache-friendly request path; a real-time path only where it's needed. |
| Hot-reload | build-before-swap around an `atomic.Pointer` | Schema changes never drop a connection or expose a half-built schema. |
| Access control | default-deny `@scoped` + an RBAC/ABAC engine, enforced in hooks | No resolver path can forget the check; see [Permissions & scoping](permissions-and-scoping.md). |
| Identity | bearer tokens — API keys + OIDC-minted JWTs; **no password storage** | Credential handling is delegated to identity providers; see [Auth & identity](auth-and-identity.md). |
| File bytes | presigned transfer direct to the storage backend | Bytes never transit the server; see [Files & storage](files-and-storage.md). |
| Deletes | hard delete (`deleteX` issues a real `DELETE`) | No hidden soft-delete convention baked into the engine — keeping it dumb. |
| Extensibility | out-of-process plugins over reverse-RPC | Behavior the schema can't express lives outside the engine; see [Plugins](plugins.md). |
| Deployment | one self-migrating binary, appliance model | One RPM, one systemd unit, one command (`omni deploy`); see [Deployment](deployment.md). |
| Resident capabilities | exactly one omni server; everything else is an omni plugin reached as `POST /plugin/<handler>` | Another standalone service is another address to configure and start; see the paragraphs below the table. |

**There is exactly one omni server.** Every other resident capability is an omni plugin with a reverse-RPC handler: it lives in `omni/plugins/<name>/`, is its own Go module, imports only the public SDK, and is reached as `POST /plugin/<handler>` with the key the caller already holds. It is never a standalone service on its own port. Why: a standalone service is another address to configure and another process to start, and it fails silently across network namespaces — a NAT-mode WSL2 `localhost` is not the host's `localhost`. See [Plugins](plugins.md).

Large payloads use the federated pattern: the caller sends a `file_id`, and the plugin mints its own presigned URL and pulls the bytes from the blob store (see [Files & storage](files-and-storage.md)). Routing bytes through the reverse-RPC websocket sends them through the server twice, once in and once out.

Small payloads may go inline in the reverse-RPC request.

## See also

- [Introduction](introduction.md) — what omni is and who talks to it.
- [Philosophy](philosophy.md) — the bets this architecture realizes.
- [Schema DSL](schema-dsl.md) — the language the parser reads.
- [Hooks & lifecycle](hooks-and-lifecycle.md) — what runs around each resolver.
- [Schema management](schema-management.md) — plan/apply and the reload path.
- [Getting started](getting-started.md) — run all of this end to end.
