# garnish/codegen — Design & Build Plan

> Master design reference for the `codegen` generator and the garnish
> connector. This is a **living document** — see §B.0. Per-chunk plans are
> derived from it.

## Status

- **Chunk 1 (Phases A0–A1) — complete (2026-05-20).** The `codegen` module,
  the DSL lexer/parser/IR/validation, the example schema, and the `generate`
  CLI are in place.
- **Chunk 2 (Phase A3) — complete (2026-05-20).** The `gen/models` generator
  emits one Go row struct per table into `generated/models/`.
- **Chunk 3 (Phase A5) — complete (2026-05-20).** The `gen/graphql` generator
  emits `generated/graph/schema.graphql` — scalars, Node, object types with
  forward/reverse relations, connections, filter/sort inputs, create/update
  inputs, Query, Mutation, and the transaction mutation. `@timestamps`
  expansion was lifted into the parser; `gen/genfile` holds the shared File
  type.
- **Chunk 4 (Phase A2) — complete (2026-05-20).** The `gen/migration`
  generator emits `generated/atlas/schema.hcl` — one Atlas table block per
  table with columns, primary key, unique/btree/GiST/GIN indexes, foreign
  keys, and check constraints. The Atlas and sqlc CLIs are now installed; the
  emitted HCL was validated as syntactically valid with `atlas schema fmt`.
- **Chunk 5 (Phase A4) — complete (2026-05-20).** The `gen/queries` generator
  emits the sqlc inputs — `generated/db/schema.sql` (plain DDL) and the
  `generated/queries/*.sql` CRUD / FK-batch / ltree / permission queries — and
  the committed `sqlc.yaml`. `sqlc compile` type-checks every query against the
  DDL with no database. The four IR-projection generators (models, GraphQL
  SDL, Atlas HCL, sqlc SQL) are now all in place.
- **Chunk 6 (Track C2) — complete (2026-05-20).** garnish's
  `internal/project/dslemit` package emits schema DSL text from a
  `project.Document` — the inverse of the parser. Built emitter-first, against
  garnish's current domain model; the contract is proven by feeding its output
  through the codegen parser (and the full generator). C1 (extending garnish's
  domain model for the DSL-only attributes) is re-sequenced to land with the
  designer UI that authors them.
- **Chunk 7 (Phase A6) — complete (2026-05-21).** gqlgen is integrated:
  `gqlgen.yml` drives `gqlgen generate` over the emitted SDL, producing the
  exec engine, GraphQL models, and resolver stubs under `generated/graph/`;
  `cmd/server` serves the schema. The skeleton compiles and runs — playground
  and introspection verified — with gqlgen's not-implemented resolver stubs.
  The enriched resolver-stub generator is re-sequenced as the A6–A8 capstone.
- **Chunk 8 (Phase A7) — complete (2026-05-21).** The `gen/dataloader`
  generator emits `generated/dataloaders/loaders.go` — the `Loaders` registry
  (one `dataloadgen` loader per foreign-key relation, forward and reverse), the
  injectable `Fetchers`, and `NewLoaders`. Typed against `generated/models`;
  compiles as part of the module.
- **Chunk 9 (Phase A8) — complete (2026-05-21).** The hand-written
  `internal/permissions` engine resolves RBAC+ABAC decisions: deny-wins
  precedence over role rules, an ABAC evaluator (eq/neq/ordering/in/nin/
  between, `{{user.id}}` placeholders), and a version-keyed rule cache. The
  rule-resolution query is injected, so the engine is database-free and fully
  unit-tested. This completes the A6–A8 group.
- **Chunk 10 (Phase A9) — complete (2026-05-21).** `internal/ltree` builds and
  validates Postgres ltree paths — `Label` (uuid→label), `Child` (parent +
  id→path), `Valid`. Stdlib-only, fully tested. Subtree moves are absent by
  design (no v1 reparenting).
- **Chunk 11 (Phases A12, A10) — complete (2026-05-21).** Two hand-written
  engines: `internal/ratelimit` (per-user query-time token bucket, idle
  eviction, HTTP middleware) and `impl/auth` (JWT issue/verify, API-key
  generate/hash/verify, the authenticating HTTP middleware with injected
  database lookups). Both fully unit-tested.
- **Capstone — complete (Chunk 12, 2026-05-21).** The resolver layer is
  generated and the server compiles with real resolvers. `gen/convert` emits
  the sqlc↔gqlgen conversions (`generated/convert/convert.go`); `gen/resolvers`
  emits the gqlgen `ResolverRoot` (`generated/graph/resolvers.go`) — every CRUD
  resolver authorizes the context user against the permission engine, then
  calls the sqlc query layer through the conversions. `gen/gqlname` reproduces
  gqlgen's identifier mangling so the generators predict its names without
  importing its codegen tree. gqlgen's `resolver:` block is dropped; a
  `tools.go` pins gqlgen for `go run`; `cmd/server` wires the resolver root to
  a pgx pool and the permission engine. `go build`, `go vet`, `go test` all
  pass; the server serves the playground and answers introspection.
- **Chunk 13 — complete (2026-05-21).** A14 (transaction mutation) and A11
  (audit). `gen/resolvers` was refactored so each table's CRUD is a named
  function the resolver methods and the new transaction dispatcher share. The
  `transaction` mutation runs every operation on one `pgx.Tx`. `internal/audit`
  writes `audit_log` rows; `@audit` tables' mutations run in a transaction that
  commits the mutation and its audit row together. `gen/migration` emits the
  `audit_log` table. `go build`, `go vet`, `go test` all pass; the server
  serves.
- **Chunk 14 — complete (2026-05-21).** A13 (event bus and subscriptions).
  `internal/eventbus` carries mutation events: `Notify` (transactional
  `pg_notify`), `Hub` (in-memory fan-out), `Listener` (the `LISTEN` loop).
  `gen/graphql` emits a `Subscription` type (one `<table>Changed` field) and
  `ChangeEvent`. `gen/resolvers` was uniformized — *every* mutation now runs in
  a transaction that commits the change, its audit row, and a `NOTIFY`
  together — and emits per-table subscription resolvers with per-event
  permission filtering. `cmd/server` runs the listener. `go build`, `go vet`,
  `go test` all pass; the server serves the `Subscription` schema. This
  completes the A9–A14 group — every hand-written engine is in place.
- **Chunk 15 — complete (2026-05-21).** B1 (the generation HTTP service). A new
  `gen/pipeline` package factors the seven-generator run out of `cmd/generate`;
  `internal/genservice` exposes it as an authenticated `POST /generate`
  endpoint that turns an uploaded DSL into generated Go model files (or a
  parser error); `cmd/genservice` is the entrypoint. `go build`, `go vet`,
  `go test` all pass; the service was smoke-tested against the canonical
  schema.
- **Chunk 16 — complete (2026-05-21).** B2, verified with Docker. Postgres
  runs in a container (`ops/docker-compose.yml`); the generated schema applies
  to it; `cmd/server` runs against it. A new `tests/integration` package
  exercises the whole stack against the real database — the sqlc query layer,
  the permission engine's ltree-walking query, the resolvers (transaction +
  permission gate), and the LISTEN/NOTIFY event bus — all four tests pass. The
  run surfaced and fixed a real bug: `ResolvePermissions` denied everything
  because the resolvers pass an empty target path. A `Makefile` captures the
  pipeline. `go build`, `go vet`, `go test` all pass.
- **Chunk 17 — complete (2026-05-21).** C3 (the garnish connector). garnish's
  new `internal/project/connector` package is the client side of the B1
  service: `Generate` ships DSL text to `POST /generate` with the admin key as
  a Bearer token and returns the generated Go model files (or the server's
  parser/generator error); `LoadConfig` reads the per-project
  `.garnish-codegen.json` (service URL + API key). stdlib-only — no new garnish
  dependency. `go build`, `go vet`, `go test` pass for the package.
- **Chunk 18 — complete (2026-05-21).** C4a (connector wire-in). The Designer
  gained a `Generate Server` command (`codegen.generate`): it emits the
  schema DSL with `dslemit`, ships it through the C3 `connector`, and writes
  the returned Go model files into the project (`writeModelFiles`, atomic,
  with a path-escape guard). It self-reports — never a dead control — when
  there is no canvas, the project is unsaved, or no `.garnish-codegen.json`
  exists. Retirement of `serveremit/`/`modelemit` is deferred (the remote path
  is not yet proven against a live server). `go build`/`go vet` pass; the
  `writeModelFiles` path-guard is unit-tested.
- **Chunk 19 — complete (2026-05-21).** C4b (the GraphQL `DataSource`, query
  side). A new top-level garnish package, `gqlsource`, implements glimmer's
  `lists.DataSource` against a remote GraphQL backend: `Children` issues a
  Relay-style connection query over HTTP and pages strictly forward by cursor;
  `Columns` advertises the configured column layout; `Changes` is the
  subscribable broadcast point (driven by `Reload` until the subscription feed
  lands). Generic — the query name and column→field mapping are config, not
  generated code; stdlib `net/http` only. `go build`/`go vet` pass; 12 tests
  cover paging, cursors, errors, and auth against an httptest GraphQL stub.
- **Chunk 20 — complete (2026-05-21).** C4b-subscriptions. `gqlsource` gained
  `Source.Watch(ctx)`: it holds a GraphQL subscription open and republishes
  every backend change to `Changes()` as a `ChangeReload`. The WebSocket
  client is **hand-rolled on the `net` stdlib** — RFC 6455 handshake +
  framing, the `graphql-transport-ws` subprotocol — so the package stays
  dependency-free. It is native-only by design (a raw socket has no
  browser/wasm form); a wasm build gets a separate transport later. `go
  build`/`go vet` pass; 27 test cases (frame round-trips, the handshake, the
  subscription exchange over an in-memory `net.Pipe`) pass.
- **Chunk 21 — complete (2026-05-21).** A15 (bootstrap migration and CLI).
  C4c (retirement) was skipped — it is gated on a proven live round-trip that
  no deployed service yet provides — so the build advanced to Track A. A new
  `gen/bootstrap` generator emits `generated/bootstrap`: an idempotent `Run`
  that seeds the root group, the admin user, the plugin and system_admin
  roles, system_admin's read+write permission on every table, and the admin's
  membership. `cmd/server` gained a `bootstrap` subcommand (password from an
  env var, never a flag). Verified end to end against the Docker Postgres —
  the seed creates the right rows, re-runs without duplication, and leaves an
  admin the permission engine resolves to full access. `go build`/`go vet`/
  `go test` pass; all five integration tests pass.
- **Chunk 22 — complete (2026-05-21).** A16 (backup and recovery). Operational
  infrastructure for continuous WAL archiving to Backblaze B2 via WAL-G: the
  `postgresql.conf` snippet, the WAL-G env template, the nightly `backup.sh`,
  `restore.sh`, the monthly `verify-recovery.sh` drill, and a
  `docs/backup-recovery.md` runbook. `cmd/server` gained `GET /health/backup`,
  which reads `pg_stat_archiver` and reports whether WAL archiving is keeping
  up. Scripts pass `bash -n`; the module builds and vets; the health query was
  checked against the Docker Postgres. WAL-G itself cannot be exercised here
  (no WAL-G binary, no B2) — A16 is "set up before production" infrastructure.
- **Chunk 23 — complete (2026-05-21).** A17 (testing infrastructure). The
  genuine gap was a drift guard: `tests/generator/golden_test.go` reruns
  `pipeline.Generate` on the canonical schema and asserts every output is
  byte-identical to the checked-in `generated/` tree, so a stale tree fails
  `go test ./...`. A `test-all` Makefile target regenerates then builds and
  tests. A `.github/workflows/codegen-ci.yml` runs build/vet/test (the drift
  guard included) plus the integration tests against a Postgres service
  container. The sketch's separate permission-scenario and HTTP-server test
  files were not created — already covered, or blocked (see the A17 notes).
- **Chunk 24 — complete (2026-05-22).** A18 (observability), the package and
  the boundary instrumentation. A new hand-written `internal/observability`
  is stdlib-only (`log/slog` + `sync/atomic`): an `Observer` bundling a JSON
  logger and an in-memory metric `Registry` (counters + timers, Prometheus
  text at `/metrics`), plus in-process `Span` tracing keyed by a per-request
  trace id. `cmd/server` wraps the GraphQL handler in the request-logging /
  timing middleware, serves `/metrics`, and attaches a pgx `QueryTracer` so
  every DB query's duration is recorded. `go build`/`go vet`/`go test` pass.
  Per-resolver and per-engine instrumentation, and the generator debug mode,
  are deferred — see the A18 notes.
- **Chunk 25 — complete (2026-05-22).** A19 (plugin SDK + docs), bar the
  override guide. `docs/permission-model.md` and `docs/plugin-development.md`
  are written; `examples/plugins/hello-world/` is a stdlib-only example
  plugin (an API-key GraphQL client) that builds with the module;
  `docs/dsl-reference.md` already existed from Chunk 1. `docs/override-guide.md`
  is **blocked** — writing it surfaced that the override mechanism cannot work
  as wired: an override method on a `generated/graph` resolver type must be
  declared in `package graph`, but `impl/resolvers/` is a different directory
  (a different package), so a method-style override there cannot compile. The
  override mechanism needs a design decision before the guide can be honest —
  see the A19 notes.
- **Chunk 26 — complete (2026-05-22).** The override mechanism, fixed — A19 is
  now done. An `impl/resolvers/` file is a *source fragment*: the generator
  parses it, lifts out each resolver method, and **injects that source** into
  `generated/graph/resolvers.go` in place of the method it would have emitted,
  so the generated file always compiles (no hole). `ScanOverrides` now returns
  method name→source; `emit` injects it; the fragment need not compile on its
  own. `docs/override-guide.md` documents it with a worked example.
  `go build`/`go vet`/`go test` pass; the generator drift test confirms the
  no-override output is unchanged.
- **Chunk 27 — complete (2026-05-22).** The deferred A18 instrumentation —
  resolver and permission timing. `gen/resolvers` now emits a timing span at
  the top of every resolver method (`resolver_<Name>`) and around every
  permission check (`permission_resolve`): the `Resolver` prelude gained an
  `Observe *observability.Observer` field and a nil-safe `span` helper, each
  generated method opens `r.span(ctx, …)` with a deferred end, and `cmd/server`
  wires `Observe`. Regenerated; `go build`/`go vet`/`go test` pass and the
  drift test matches. Rate-limit and audit-write-failure instrumentation stay
  deferred — see the A18 notes.
- **Chunk 28 — complete (2026-05-22).** The server's request chain — auth +
  rate limiting — is wired. `cmd/server` now fronts `/query` with
  observability → authentication → rate-limiting → the gqlgen handler: a
  request is timed, its API key (or JWT) resolved to a user (401 otherwise),
  and rate-limited per user (subscriptions bypass the limiter, which charges
  request duration). API-key hashing moved from bcrypt to SHA-256, so a
  presented key resolves to its row with one indexed lookup (a 256-bit random
  key has nothing to brute-force; bcrypt is for passwords). The observability
  middleware counts `graphql_ratelimited_total` on a 429. A new
  `tests/integration/server_test.go` proves it end to end: a valid key reaches
  the resolvers and passes the permission gate; no key / a bad key gets 401.
  `go build`/`go vet`/`go test` pass; all six integration tests pass.
- **Remaining (gated or out of scope), reported to the user:** C4c (retire
  `serveremit/`) — gated on a proven live round-trip against a *deployed*
  generation service, which does not exist. The B2 build-and-host
  *orchestration as a service* (genservice building/hosting/redeploying on
  upload) — a substantial feature, not a loose end. The generator debug mode
  and the audit-write-failure metric — low-value, deliberately deferred. A JWT
  login endpoint and a real `permission_version` column — the follow-up that
  makes the JWT auth path (dormant in v1) live. Track A is otherwise complete.

## B.0 — Chunk workflow (read this first)

This document is the **source of truth** for the build, and a **living
document** — revised as phases complete and as execution reveals corrections.
`garnish/codegen/docs/design.md` is the canonical living copy.

Work proceeds in **chunks of roughly 2–5 phases** (see §B.10 for the
grouping). At **every chunk boundary** — on finishing a chunk and before
planning or executing the next:

1. **Re-read this document in full.** Never plan a chunk from memory or from a
   stale earlier plan — the phase specs below are the authority.
2. **Update this document.** Mark completed phases done; fold in what the last
   chunk revealed — corrected assumptions, new constraints, resolved open
   questions, file paths that turned out different from the sketch. Adjust the
   upcoming phase specs so they match reality.
3. **Derive the next chunk's detailed plan** from the relevant phase sections
   here: a concrete file list, the types and algorithms involved, and a
   verification section — at the depth used for Chunk 1.

Every per-chunk plan is a *projection of this document*, never a parallel copy
that can drift. If a chunk plan and this document disagree, this document wins
— so keep it current.

## B.1 Project overview

A code generator that produces a complete GraphQL server in Go from a custom
schema DSL. The generated server provides CRUD over Postgres with:

- Infinitely nestable groups (Postgres `ltree`)
- Per-group role definitions
- RBAC + ABAC permission system
- Plugin-based extensibility (plugins are users with API keys)
- The server stays "dumb" — domain logic lives in plugins that call the
  GraphQL API

The schema is defined once in a DSL. Everything else — migrations, GraphQL
schema, resolvers, DataLoaders, models — is generated.

**Garnish integration.** This generator is the backend for garnish. Garnish's
UML/data model emits the DSL; the **connector** (§B.6) ships it to this
generator running on a Linux server; the server generates the GraphQL server,
builds and hosts it, and returns generated Go model files to garnish. Garnish's
widgets bind to those returned structs and talk GraphQL to the hosted endpoint.

## B.2 The three-layer architecture

This concerns the *generated server's* code, three layers, each with a clear
rule for what belongs there:

1. **Generated code** — anything mechanical and structural: CRUD resolvers,
   GraphQL types, migrations, DataLoaders, model structs. Regenerated from the
   DSL on every change. Never hand-edited. Lives in `generated/`.
2. **Hand-written engines** — generic infrastructure the generated code calls
   into: permission engine, ABAC evaluator, ltree helpers, auth middleware,
   rate limiter, audit logger. Still part of the dumb server. Hand-written
   because there is exactly one implementation, it is security-sensitive, and
   the DSL has no useful way to describe it. The engines read configuration
   from the database (permission rules, role definitions, user settings) —
   no business logic baked into code. Lives in `internal/` and `impl/`.
3. **Plugin code** — anything domain-specific: approval workflows,
   integrations, custom business rules. Lives outside the server. Plugins
   authenticate as users and call the GraphQL API.

The rule: **if it's the same for every deployment, generate it or hand-write it
once. If it varies by deployment, push it to plugins or to configuration.** The
DSL defines structure; the database defines policy; plugins define domain. The
permission engine is one hand-written component, but which roles exist, what
permissions they grant, and what ABAC conditions apply are configuration rows
admins change at runtime without redeploying.

## B.3 Core architectural decisions (locked in)

| Decision | Choice |
|---|---|
| Transport (generated server) | GraphQL only (no Protobuf) |
| Hierarchy storage | Postgres `ltree` |
| Source of truth | Custom DSL file (`schema.dsl`) |
| Migration strategy | Atlas (declarative) |
| Pagination | Relay-style cursor pagination |
| Filtering | Full operators + boolean composition |
| Override mechanism | Generation gap — hand-written resolver methods under `impl/resolvers/`, source-injected into the generated file |
| Plugin model | Plugins are users with API keys; communicate via GraphQL only |
| Rate limiting | Per-query-cost using actual query duration, in-memory token bucket |
| Permission caching | Token embeds `user_id` + `permission_version`; one indexed lookup per request |
| Audit logging | Sync middleware writing full before/after snapshots; table partitioned by month |
| Event bus | Postgres LISTEN/NOTIFY for v1 |
| Bootstrap | Generated seed migration |
| Transactions | Generated `transaction` mutation wrapping multiple operations |
| Deletion model | Hard DELETE everywhere — no soft delete, no archive tables |
| Durability | WAL-G to Backblaze B2: nightly base backup + continuous WAL archival, `archive_timeout = 60s` |
| Recovery | Point-in-Time Recovery via WAL-G restore |
| Group reparenting | Not supported in v1 — `parent_id` immutable |
| Plugin credentials | Admin-issued API keys only — no self-service signup |
| Real-time updates | GraphQL subscriptions in v1 |
| Caching / rate limit | In-memory only — single-instance deployment assumed |
| Project placement | `garnish/codegen/` — a nested Go module inside the garnish repo |
| DSL origin | Produced by garnish from its UML/data model, uploaded to the server |
| garnish↔server transport | HTTPS; garnish authenticates with an admin-issued API key |
| Server output | Builds & hosts the generated server on Linux; returns generated Go model files to garnish |

## B.4 The DSL specification

The precise, implemented grammar lives in [`dsl-reference.md`](dsl-reference.md);
this section is the overview. Full-line comments begin with `#`.

### Syntax

Positional tokens, one field per line, 1–2 lines max per column.

```
table Users {
  id          uuid     pk  default(gen_random_uuid())
  email       text         unique filter                "Login email"
  password    text         hidden                       "Bcrypt hash, never in GraphQL output"
  kind        text         default('human')             "human | plugin"
  created_at  timestamptz  default(now()) sort
}

table Groups {
  id          uuid     pk  default(gen_random_uuid())
  name        text         filter
  kind        text         filter                       "company | department | team | class"
  path        ltree        unique                       "Auto-managed, do not set manually"

  @timestamps
}

table GroupRoles {
  id          uuid     pk  default(gen_random_uuid())
  group_id    uuid         ->Groups.id
  name        text         filter
  inheritable bool         default(true)

  @timestamps
}

table RolePermissions {
  id             uuid  pk  default(gen_random_uuid())
  group_role_id  uuid      ->GroupRoles.id
  resource       text      filter
  action         text      filter
  effect         text      check(effect in ('allow','deny'))
  conditions     jsonb  ?
}

table Memberships {
  id             uuid  pk  default(gen_random_uuid())
  user_id        uuid      ->Users.id
  group_id       uuid      ->Groups.id
  group_role_id  uuid      ->GroupRoles.id

  @timestamps
}

table ApiKeys {
  id          uuid        pk  default(gen_random_uuid())
  user_id     uuid            ->Users.id
  key_hash    text            unique
  name        text                                      "Human-readable identifier"
  last_used   timestamptz  ?
  expires_at  timestamptz  ?
  created_at  timestamptz     default(now())
}

table Invoices {
  id         uuid     pk   default(gen_random_uuid())
  amount     decimal       check(amount > 0)  filter sort abac
  status     enum(draft, submitted, approved, rejected)  filter
  owner_id   uuid          ->Users.id  abac
  group_id   uuid          ->Groups.id

  @timestamps
  @scoped
  @permissions(read: member, write: admin)
  @audit
}
```

### Field token reference

After `name type`, in any order: `?` nullable · `pk` primary key · `unique` ·
`default(x)` · `check(x)` · `->Table.field` foreign key · `filter` GraphQL
filter arg · `sort` GraphQL sort arg · `abac` valid ABAC condition target ·
`hidden` excluded from GraphQL output. A trailing quoted string is the field
`Description`.

### Table-level directives

Each on its own line: `@scoped` (rows belong to a group; ltree permission
resolution) · `@permissions(read: X, write: Y)` · `@timestamps` (auto-adds
`created_at` / `updated_at`) · `@audit` (mutations write to `audit_log`).

### Supported types

`uuid`, `text`, `int`, `decimal`, `bool`, `timestamptz`, `jsonb`, `ltree`,
`enum(a, b, c)`.

## B.5 Repository layout

The generator is a **separate Go module inside the garnish repo**:
`garnish/codegen/`, module `example.com/garnish/codegen`. Garnish's
`go build ./...` does not cross into a nested module, so codegen's Linux-only
dependencies never touch garnish's build.

```
garnish/
├── codegen/                       # separate Go module — Linux generation backend
│   ├── go.mod                     # module example.com/garnish/codegen
│   ├── cmd/
│   │   ├── generate/              # the code generator CLI
│   │   ├── genservice/            # generation HTTP service (Track B)
│   │   └── server/                # generated-server entrypoint
│   ├── schema/
│   │   └── schema.dsl             # single source of truth
│   ├── docs/
│   │   ├── design.md              # this document
│   │   └── dsl-reference.md       # formal DSL grammar — the garnish↔server contract
│   ├── gen/                       # generator internals
│   │   ├── parser/                # DSL parser
│   │   ├── ir/                    # intermediate representation
│   │   ├── genfile/               # the shared File type
│   │   ├── gqlname/               # gqlgen identifier-mangling (ToGo) copy
│   │   ├── migration/             # Atlas HCL generator
│   │   ├── graphql/               # GraphQL schema generator
│   │   ├── convert/               # sqlc↔gqlgen conversion generator
│   │   ├── resolvers/             # gqlgen resolver generator
│   │   ├── dataloader/            # DataLoader generator
│   │   ├── models/                # Go model struct generator
│   │   ├── queries/               # sqlc query generator
│   │   └── pipeline/              # runs every generator over one schema
│   ├── generated/                 # generator OUTPUT — DO NOT EDIT
│   ├── impl/                      # hand-written overrides + engine wiring
│   ├── internal/                  # permissions, ltree, audit, ratelimit, eventbus, genservice
│   ├── ops/                       # docker-compose.yml — Postgres for dev/tests
│   ├── Makefile                   # generate / db-up / migrate / build / run / integration
│   └── tests/
│       └── integration/           # DB-backed end-to-end tests (skip without DATABASE_URL)
└── internal/project/
    ├── domain.go                  # EXTENDED (Track C1)
    ├── dslemit/                   # NEW (Track C2) — Document → DSL text
    └── connector/                 # NEW (Track C3) — HTTP client to the generation server
```

`internal/project/serveremit/` and `internal/project/modelemit/` are
**superseded**: server generation moves to the remote generator; model-struct
generation moves there too (the server returns the structs). They are retired
in Track C4 once the remote path is proven.

## B.6 The connector layer (garnish ↔ generation server)

### Topology

```
GARNISH (Windows)  project.Document → UML/data model
   │ C1: domain model extended to express the full DSL
   ▼
internal/project/dslemit/    → schema DSL text     (C2)
   │
internal/project/connector/  → HTTPS upload + API key   (C3)
   ▼
GENERATION SERVER (Linux, garnish/codegen/cmd/server)
   HTTP service (Track B) → generator (Track A) → builds & hosts the server
   │
   ▼ response: { status, endpoint URL, generated Go model files }
GARNISH writes the model files in; widgets bind and talk GraphQL to the endpoint.
```

The **DSL text format is the contract.** Garnish emits it; the server parses
it. The two sides develop independently, so the grammar is a first-class,
precisely-specified artifact (`docs/dsl-reference.md`), and a shared corpus of
example `.dsl` files keeps the emitter (C2) and parser (A1) in sync.

### Gap analysis — garnish's current model vs. the DSL

Garnish's `TableField` (`internal/project/domain.go`) captures only `Name`,
`Type` (a Go type string), and `Validators`. It **cannot yet express**:
`nullable` as a first-class flag, `pk` (always an implicit UUID `id`),
`unique`, `default`, `check`, FK-as-field (`Reference` edges are semantic-only,
not column-level FKs), `filter`, `sort`, `abac`, `hidden`, enums, or any table
directive. Closing this gap is Track C1. It is **not** a prerequisite for the
emitter (C2): `dslemit` works against the current model, emitting the DSL
subset garnish can already express (name, type, nullability, foreign keys, a
synthesized pk, `@timestamps`). C1 enriches that output and lands with the
designer UI that authors the new attributes.

### Server-side responsibilities

The generation service: accept an authenticated DSL upload; run the generator;
**build** the generated server; **host** it on the Linux box (provision
Postgres, run it, health-check, redeploy on a new upload); **return** to
garnish a status, the live endpoint URL, and the generated Go model files
(plain structs, no garnish/glimmer concepts — respects "no leaky
abstractions").

## B.7 Build plan — Track A: the generator (`garnish/codegen/`)

### Phase A0 — Project skeleton — ✅ Complete (Chunk 1)

The `example.com/garnish/codegen` module and the directory layout in §B.5 are
created. Dependencies are added **incrementally as each phase needs them** (not
all up front — avoids unused-dependency noise): `gqlgen` (A5/A6), `sqlc`
(A4 — a CLI), Atlas CLI (A2 — installed separately, document the version),
`pgx` (A8+), `golang-jwt/jwt` (A10), `google/uuid`, `golang.org/x/time/rate`
(A12). Chunk 1's `go.mod` is stdlib-only.

Task runner deferred: Chunk 1 uses plain `go` commands; a `Makefile` (fine —
the generator builds on Linux) with `generate` / `migrate` / `test` / `dev`
targets is added once the pipeline gains Atlas/sqlc/gqlgen steps.

### Phase A1 — DSL parser and IR — ✅ Complete (Chunk 1)

Files: `gen/ir/types.go`, `gen/ir/doc.go`, `gen/parser/lexer.go`,
`gen/parser/parser.go`, `gen/parser/validate.go`, `gen/parser/doc.go`,
`gen/parser/parser_test.go`, `cmd/generate/main.go`, `schema/schema.dsl`,
`docs/dsl-reference.md`.

The IR is `Schema → TableDef → FieldDef` (see `gen/ir/types.go`).
`parser.Parse(filename, src)` lexes, parses, and validates, returning either a
fully-validated `ir.Schema` or a `file:line: message` error. Validation
enforces: every `->Table.field` resolves; FK base types match; exactly one
`pk` per table; field names unique per table and enum values unique per field;
reserved/invalid table names rejected; `@scoped` tables have a `group_id` FK.
`cmd/generate` parses a `.dsl` file and prints the IR (no code emission yet).

**Chunk 1 notes (folded back per §B.0):**
- The DSL supports full-line `#` comments; the original spec omitted them.
- The "`ltree` only on hierarchical tables" rule is **deferred**: the DSL has
  no opt-in directive to mark a table hierarchical, and the canonical schema
  uses `ltree` on `Groups` with no marker. Revisit if a `@hierarchical`
  directive is introduced; until then `ltree` is an ordinary type.
- Source line numbers are tracked inside the parser for error messages; the
  `ir` types carry no source positions.
- `enum(...)`, `default(...)`, `check(...)` require no space before `(`.

### Phase A2 — Atlas migration generation — ✅ Complete (Chunk 4)

Files: `gen/migration/atlas.go`, `gen/migration/doc.go`,
`gen/migration/atlas_test.go`.

`migration.Generate(ir.Schema)` emits a single file, `atlas/schema.hcl` (under
`generated/`): a `schema "public"` block, then one `table` block per table —
columns (type, nullability, `default = sql(...)`), `primary_key`, unique
indexes, plain btree indexes for FK/`filter`/`sort` columns, GiST indexes for
`ltree` columns, GIN indexes for `jsonb` columns, `foreign_key` blocks, and
`check` constraints.

Atlas workflow (unchanged): the developer/CI runs `atlas migrate diff <name>
--to file://generated/atlas/schema.hcl --dev-url docker://postgres/16` to emit
a SQL migration, reviews it, commits HCL + SQL, then `atlas migrate apply`.

**Chunk 4 notes (folded back per §B.0):**
- Type mapping: `uuid`→`uuid`, `text`→`text`, `int`→`bigint`,
  `decimal`→`numeric`, `bool`→`boolean`, `timestamptz`→`timestamptz`,
  `jsonb`→`jsonb`, `ltree`→`sql("ltree")`.
- `enum` is stored as a `text` column plus a `check (col IN (...))` constraint
  — this avoids native Postgres enum types and their awkward `ALTER TYPE`. The
  Go and GraphQL layers still treat it as an enum; the values match.
- `default(x)` is emitted as `default = sql("x")` — the DSL default text is
  passed through verbatim as a SQL expression.
- Index naming: `<table>_<col>_{key,idx,gist,gin}`. A unique column gets only
  the unique index (it covers btree lookups).
- The `ltree` extension is not yet declared; an applied migration needs
  `CREATE EXTENSION ltree` (handle when migrations are wired up).
- The emitted HCL is valid but not aligned to Atlas's canonical formatting
  (cosmetic; `atlas migrate diff` does not care).

**Verification status:** `atlas schema fmt` confirmed the HCL is syntactically
valid. The full `atlas migrate diff` round-trip against Postgres needs a
running Postgres (Docker) and is deferred to CI / a dev run.

### Phase A3 — Model generation — ✅ Complete (Chunk 2)

Files: `gen/models/models.go`, `gen/models/doc.go`, `gen/models/models_test.go`;
`cmd/generate/main.go` gained a `-out DIR` flag that writes generated code.

`models.Generate(ir.Schema)` returns one gofmt-formatted Go file per table,
`models/<table>.go`: a struct with `db:"column"` tags, a `TableName()` method,
and a string type + constants for each enum field. `generate -out DIR` writes
them; `generated/models/` holds the output for the canonical schema and
compiles as part of the module. **These model files are the artifact returned
to garnish (Track B/C).**

**Chunk 2 notes (folded back per §B.0):**
- DSL→Go types: `uuid`/`text`/`ltree`→`string`, `int`→`int64`,
  `decimal`→`string`, `bool`→`bool`, `timestamptz`→`time.Time`,
  `jsonb`→`json.RawMessage`, `enum`→a generated `<Table><Field>` string type;
  nullable fields become pointers. `uuid`/`decimal`→`string` keeps the
  generated package stdlib-only; revisit when pgx/sqlc land (A4/A8).
- Model struct name = table name verbatim (no singularization — that needs an
  inflection library); DB table name = the lowercased table name.
- `@timestamps` expansion was lifted into the parser in Chunk 3 (when A5 became
  the second consumer); every generator now sees created_at/updated_at as
  ordinary fields.
- Hidden fields stay in the model struct (the DB layer sees them); they are
  excluded later, in the GraphQL/resolver layer.

### Phase A4 — sqlc query generation — ✅ Complete (Chunk 5)

Files: `gen/queries/doc.go`, `gen/queries/queries.go`, `gen/queries/crud.go`,
`gen/queries/relations.go`, `gen/queries/ltree.go`,
`gen/queries/permissions.go`, `gen/queries/schema.go`,
`gen/queries/queries_test.go`; `sqlc.yaml` at the module root.

`queries.Generate(ir.Schema)` emits the SQL files sqlc compiles into type-safe
Go: the DDL schema (`db/schema.sql`); one query file per table
(`queries/<table>.sql` — `<Table>Create`/`GetByID`/`List`/`Update`/`Delete`,
then a `<Table>By<Field>ID` batch fetch per foreign key); one ltree query file
per table with an ltree column (`queries/<table>_ltree.sql` — descendants,
ancestors, children); and — when the schema defines the five permission tables
— the ltree-walking `ResolvePermissions` query (`queries/permissions.sql`).

**Chunk 5 notes (folded back per §B.0):**
- sqlc cannot read the Atlas HCL, so the queries generator also emits a plain
  SQL DDL, `generated/db/schema.sql` (`gen/queries/schema.go`). It is sqlc's
  schema input only; the Atlas HCL stays the migration source of truth. Both
  are projections of the same IR — no drift. `schema.sql` omits indexes (sqlc
  ignores them) and adds foreign keys with `ALTER TABLE` after every
  `CREATE TABLE`, so table order cannot leave a reference dangling.
- `expandTimestamps` (parser) now stamps the auto-added `created_at`/
  `updated_at` with `default(now())`, so an INSERT can omit them. This also
  gave the Atlas HCL a `default = sql("now()")` on those columns — a latent
  gap closed.
- `GroupsMoveSubtree` is **not** emitted — §B.11.1 fixes group reparenting as
  out of v1, contradicting this phase's original wording. The ltree queries
  are descendants / ancestors / children only.
- ltree queries are generated for **any** table with an ltree column, not
  hardcoded to `Groups` — schema-driven, like the rest of the generator.
- The permission query is emitted only when the schema defines `Users`,
  `Groups`, `GroupRoles`, `RolePermissions`, and `Memberships`. It uses the
  lower-cased table names (`grouproles`, `rolepermissions`) the model and
  migration generators already use.
- `<Table>List` is keyset-paginated on the primary key (`sqlc.narg('after')`
  cursor, `sqlc.arg('limit')`). Dynamic filter/sort is **deferred to the
  resolver layer (A6)** — GraphQL's composable AND/OR/NOT filter tree has no
  single static-SQL form sqlc can compile.
- `sqlc.yaml` is committed config at the module root (not generated — as A6's
  `gqlgen.yml` will be); it carries an `ltree`→`string` Go-type override.

**Verification status:** `sqlc compile` type-checks every generated query —
CRUD, FK batch fetches, ltree, and the permission query — against the DDL with
no database, and exits 0 (confirmed genuine by injecting a bad column and
seeing sqlc report it with a `file:line`). Running `sqlc generate` to produce
the Go code (and adding the `pgx` dependency) is A6.

### Phase A5 — GraphQL schema generation — ✅ Complete (Chunk 3)

Files: `gen/graphql/graphql.go`, `gen/graphql/types.go`, `gen/graphql/inputs.go`,
`gen/graphql/doc.go`, `gen/graphql/graphql_test.go`.

`graphql.Generate(ir.Schema)` emits a single file, `graph/schema.graphql`:
custom scalars (`Decimal`, `JSON`, `Time`), the `Node` interface, `PageInfo`,
one object type per table (non-hidden fields + forward relations from FKs +
reverse relation lists), Relay `<Table>Connection`/`<Table>Edge` types, filter
inputs (shared scalar filters + per-enum + per-table with `and`/`or`/`not`),
sort inputs, create/update inputs, the `Query` and `Mutation` roots, and the
`transaction` mutation with its types.

**Chunk 3 notes (folded back per §B.0):**
- GraphQL type mapping: `uuid`→`ID`, `text`/`ltree`→`String`, `int`→`Int`,
  `decimal`→`Decimal`, `bool`→`Boolean`, `timestamptz`→`Time`, `jsonb`→`JSON`,
  `enum`→a `<Table><Field>` enum type. Field names are camelCased.
- Filter operators are by base type (the original "with/without filter hint"
  split was dropped): `uuid`→eq/neq/in; `text`/`ltree`→+like/ilike;
  `int`/`decimal`/`timestamptz`→ordered + between; `bool`→eq; `enum`→eq/neq/in.
  Only fields marked `filter` get an entry in their table's filter input.
- Forward relation field = FK column minus `_id`; reverse relation field = the
  referencing table name, lower-camel. Multiple FKs from one table to the same
  target are not yet disambiguated (no collision in the canonical schema).
- Create input excludes the pk, `created_at`/`updated_at`, and `ltree` columns;
  it keeps `hidden` fields (write-only, e.g. `password`). A create field is
  non-null when it is required and has no default; update fields are all
  optional.
- A table with zero writable fields would yield an invalid empty input — not
  guarded (every canonical table has writable fields).

### Phase A6 — gqlgen integration — ✅ Complete (Chunk 7)

Files: `gqlgen.yml` (committed config at the module root); the gqlgen-generated
`generated/graph/generated.go` (execution engine), `generated/graph/model/
models_gen.go` (GraphQL models), `generated/graph/resolver.go` (resolver
stubs); `cmd/server/main.go` (the server entrypoint).

`gqlgen.yml` points gqlgen at `generated/graph/schema.graphql` (emitted by
`cmd/generate`); `go run github.com/99designs/gqlgen generate` produces the
exec engine, models, and resolver stubs. The custom scalars bind as
Decimal→string, JSON→`graphql.Any`, Time→`time.Time`. `cmd/server` serves the
schema over HTTP with a GraphQL playground.

**Chunk 7 notes (folded back per §B.0):**
- gqlgen is a separate pipeline step, like Atlas (A2) and sqlc (A4): the
  generator emits the SDL, gqlgen consumes it. `gqlgen.yml` is committed
  config, not generated output.
- gqlgen generates its own models (no `autobind`); reconciling them with
  `generated/models` (A3) is deferred — the skeleton is self-contained.
- gqlgen's `resolver.go` is the one file gqlgen itself treats as
  hand-editable (it appends new resolvers, preserves bodies). At this phase it
  holds gqlgen's `panic("not implemented")` stubs.
- The **enriched resolver-stub generator** the original A6 spec described
  (`gen/resolvers/`, emitting resolvers that call the permission engine, the
  sqlc queries, and the DataLoaders, with `impl/resolvers/` override detection
  via `go/ast`) is **re-sequenced as the A6–A8 capstone**: it targets APIs that
  A7 (DataLoaders) and A8 (permission engine) have not built yet, so writing it
  now would be guesswork. It lands once those exist.
- Adding gqlgen bumped the module to `go 1.25` and pulled in gqlgen's
  dependency tree — the first non-stdlib dependencies, isolated by design in
  the nested codegen module.

**Verification status:** `go build ./...`, `go vet ./...`, and `go test ./...`
all pass. The server binary builds; started, it serves the GraphQL playground
(HTTP 200) and answers an introspection query — the generated schema executes.
Resolver queries panic with "not implemented" until the capstone.

### Phase A7 — DataLoader generation — ✅ Complete (Chunk 8)

Files: `gen/dataloader/doc.go`, `gen/dataloader/dataloader.go`,
`gen/dataloader/dataloader_test.go`; output `generated/dataloaders/loaders.go`.

`dataloader.Generate(ir.Schema)` emits the DataLoader registry: a `Loaders`
struct with one loader per foreign-key relation, a parallel `Fetchers` struct
of injectable batch-fetch funcs, and `NewLoaders`. Two loaders per relation —
a by-id loader (`<Target>ByID`, the forward relation, one parent row per key)
and a by-foreign-key loader (`<Source>By<Field>`, the reverse relation, the
matching child rows per key).

**Chunk 8 notes (folded back per §B.0):**
- The original spec's hand-rolled loader struct (`fetch`/`cache`/"batching
  mechanism") is superseded by Go generics + the `dataloadgen` library: the
  generator emits the *typed registry*, `dataloadgen` provides the batching.
  Loaders are `*dataloadgen.Loader[string, V]`.
- Loaders are typed against `generated/models` (A3) — verbatim, predictable
  type names — not gqlgen's `model` package, which mangles initialisms
  (`ApiKeys`→`APIKeys`). The models→GraphQL-model conversion is a
  resolver-layer (capstone) concern.
- The batch-fetch funcs are injected via `Fetchers`, so the generated package
  has no dependency on the sqlc query layer; the request middleware (a later
  phase) supplies a database-backed `Fetchers`.
- The context plumbing (storing `*Loaders` per request, a `For(ctx)`
  accessor) is hand-written middleware, not generated — it lands with the
  resolver capstone.
- `dataloadgen` is the second non-stdlib dependency, after gqlgen.

**Verification status:** `go build`/`go vet`/`go test` pass; the emitted
`generated/dataloaders/loaders.go` compiles as part of the module; output is
deterministic (byte-identical across runs).

### Phase A8 — Permission engine (hand-written) — ✅ Complete (Chunk 9)

The most security-critical hand-written component. NOT generated.

Files: `internal/permissions/engine.go`, `abac.go`, `cache.go`, `types.go`,
`engine_test.go`.

Resolution algorithm, given `(user_id, resource_type, action, optional resource_instance)`:

1. Check cache `(user_id, permission_version) → effective permissions`. Hit and
   `resource_instance` nil → return cached decision.
2. On miss, run the permission resolution SQL: joins memberships → group_roles
   → role_permissions; filters with ltree `@>` to find ancestor groups; orders
   by depth DESC.
3. Apply precedence: any explicit deny → deny, stop; deepest unconditional
   allow → allow; conditional allows → defer to the ABAC evaluator.
4. If conditional rules exist and a `resource_instance` is provided: evaluate
   each condition against `(user, resource, env)`; apply the same precedence
   (deny wins).
5. Default deny if nothing matched.

ABAC evaluator: operators `eq, neq, lt, lte, gt, gte, between, in, nin`;
attribute namespaces `user.*`, `resource.*`, `env.*`. Condition JSON:

```json
{
  "operator": "and",
  "rules": [
    {"attribute": "resource.amount", "op": "lte", "value": 50000},
    {"attribute": "resource.owner_id", "op": "eq", "value": "{{user.id}}"}
  ]
}
```

`{{user.id}}` / `{{resource.X}}` are placeholders resolved at evaluation time.

Cache invalidation: every user has a `permission_version int` column, bumped
when memberships/roles change; the cache key includes the version, so changes
invalidate naturally.

**Chunk 9 notes (folded back per §B.0):**
- Files as specified plus `doc.go` and `abac_test.go`; the package is
  `internal/permissions`, stdlib-only — no database, no external dependency.
- The resolution SQL (step 2) is reached through an injected `RuleResolver`
  func, so the engine is fully unit-testable: production wires it to the A4
  `ResolvePermissions` query, tests to an in-memory function.
- Precedence is **deny-wins**, exactly as the algorithm states — any applicable
  deny (unconditional, or conditional with its condition satisfied) denies
  outright. Depth orders evaluation but does not change the verdict. `Rule`
  carries `Depth` and `Inheritable` as data; inheritable-based filtering of
  ancestor-only grants is applied at the resolution-query layer (which knows
  the target group's own depth) when that layer is wired.
- The cache keys on (user, resource type, action) with the version stored in
  the entry; a version mismatch misses and the next resolve overwrites — so it
  invalidates naturally *and* stays bounded (no per-version accumulation).
- A missing ABAC attribute makes its predicate false, not an error; numeric
  comparisons coerce across Go and JSON numeric types.

**Verification status:** `go build`/`go vet`/`go test` pass; `engine_test.go`
and `abac_test.go` cover default-deny, deny-wins, conditional allow/deny, the
ABAC operators, placeholders, and version-keyed caching.

### Capstone — the resolver layer (`gen/resolvers`)

The resolver layer ties the lower layers — the gqlgen exec engine, the sqlc
query layer (`generated/db`), the DataLoaders, the permission engine — into
resolvers that do real CRUD. It is the cap of the A6–A8 group.

It is an **atomic** chunk: dropping gqlgen's `resolver:` block leaves nothing
implementing `ResolverRoot`, so `cmd/server` will not compile until the
generator emits every resolver method. There is no half-landed state.

Steps (all complete — Chunk 12, 2026-05-21):

1. ✅ `sqlc generate` over the A4 query files produced `generated/db` — a typed
   `Queries` API (`pgx`-backed). `pgx/v5` added; the module builds.
2. ✅ **`gen/convert/`** emits `generated/convert/convert.go`: per table a
   row→model, create-input→insert-params, current-row+update-input→
   update-params, and rows→Relay-connection function, plus the fixed pgtype↔Go
   scalar helpers. Drives off the IR. Hidden columns are absent from the
   row→model conversion (but kept in the create/update params — they are
   write-only, not write-never).
3. ✅ **`gen/resolvers/`** emits `generated/graph/resolvers.go`: the gqlgen
   `ResolverRoot` — per table a create/update/delete mutation and one
   paginated query, plus the transaction-mutation stub. Each body authorizes
   the context user (`auth.UserFromContext` → `permissions.Engine.Authorize`),
   calls `db.Queries` through the `convert` functions, and returns. The
   DataLoaders are not wired in — the canonical schema resolves no relation
   fields (gqlgen emits them as plain model struct fields).
4. ✅ **Override detection** — `resolvers.ScanOverrides` `go/ast`-scans
   `impl/resolvers/` for methods on `*mutationResolver`/`*queryResolver`;
   `gen/resolvers` omits any it finds, leaving a pointer comment (the
   generation-gap pattern, §B.3). No overrides exist yet.
5. ✅ **Wiring** — the `resolver:` block is dropped from `gqlgen.yml`;
   `cmd/generate` emits convert + resolvers; `cmd/server` builds a pgx pool, a
   `*db.Queries`, and a `*permissions.Engine` (its `RuleResolver` wired to the
   generated `ResolvePermissions` query) and gives them to the resolver root.

Verified: `go build ./...`, `go vet ./...`, `go test ./...` all pass; the
generators have determinism + structural unit tests; the server serves the
playground (HTTP 200) and answers an introspection query. A DB-backed smoke
test is deferred to A17.

**Chunk 12 notes (folded back per §B.0):**
- **gqlgen name mangling (the open question) — resolved by reproducing it.**
  `gen/gqlname.ToGo` is a faithful, stdlib-only copy of gqlgen v0.17.90's
  `templates.ToGo`. Importing `gqlgen/codegen/templates` was rejected: it
  drags `golang.org/x/tools` and more into the module. Parsing `generated.go`
  was rejected: it makes the generators impure and adds an ordering
  dependency. With `ToGo` reproduced, `gen/convert` and `gen/resolvers` stay
  pure `Generate(ir.Schema)` functions. `ToGo` handles both gqlgen type/field
  names and (for the canonical schema's columns) the sqlc field names — sqlc's
  and gqlgen's manglings coincide there.
- **sqlc names differ from gqlgen's two ways.** sqlc query methods and param
  structs use the *verbatim* DSL table name (`ApiKeysCreate`,
  `db.ApiKeysCreateParams`); sqlc *row* structs are *singularized*
  (`db.Apikey`, `db.User`). `convert.sqlcRowType` computes the singular; it
  matches sqlc's default inflection for the schema's regular-plural table
  names — an irregular table name would need revisiting.
- **ltree path on create is a placeholder.** A `Groups` create input carries
  no `path` (A5 excludes ltree from create inputs) but the sqlc INSERT needs
  one, so `convert` emits `newLtreePath()` — a random single-label path.
  Parent-aware path assignment is deferred: the id is DB-generated (so a
  two-step insert is needed) and the schema has no parent reference.
- **Connection `totalCount` is the page size,** not a true total — an accurate
  count needs a `<Table>Count` query (a future A4 addition).
- **Query resolvers accept `filter`/`sort` but do not apply them** — the sqlc
  List query is keyset-only. Dynamic filter/sort has no static-SQL form and
  remains a follow-up, as A4 already noted.
- **The transaction mutation is a documented stub** returning a "not yet
  implemented" error — Phase A14 implements the multi-operation dispatch. The
  method is still emitted so `ResolverRoot` stays satisfied.
- **`tools.go`** (a `//go:build tools` file blank-importing gqlgen) pins
  gqlgen's codegen dependencies so `go run github.com/99designs/gqlgen` works
  and `go mod tidy` keeps them in `go.sum`.
- **`cmd/server` did not install the authenticating middleware** (`impl/auth`)
  at the capstone — resolvers saw no context user and the permission gate
  denied every request. **Resolved in Chunk 28:** `/query` is now fronted by
  the authentication and rate-limiting middleware.
- **Defaulted create fields can under-insert.** A create-input field is an
  optional pointer when its column is nullable or has a default; a nil pointer
  becomes the Go zero value, and the sqlc INSERT names every column, so the
  SQL `DEFAULT` never fires. Fixing this belongs to the A4 query layer
  (`COALESCE`, or omit-on-null), not the resolver.

### Phase A9 — ltree helpers (hand-written) — ✅ Complete (Chunk 10)

Files: `internal/ltree/path.go`, `path_test.go`. Operations: build a child path
from parent path + new ID; convert UUID to an ltree-safe label (hyphens →
underscores); validate a path string. Subtree move is **not** in v1 — groups
have immutable parents.

**Chunk 10 notes:** Delivered as `internal/ltree` — `doc.go`, `path.go`,
`path_test.go`. `Label` maps an id (uuid) to an ltree label; `Child(parent,
id)` builds a child path (a single-label path when `parent` is `""`); `Valid`
checks a path. Stdlib-only, fully unit-tested; the package invariant — a path
`Child` builds is one `Valid` accepts — has its own regression test.

### Phase A10 — Auth middleware (hand-written) — ✅ Complete (Chunk 11)

Files: `impl/auth/jwt.go`, `apikey.go`, `middleware.go`, `context.go`.

JWT claims: `sub` (user ID), `pv` (permission_version), `kind`
("human"/"plugin"), `exp` (short — 15 min for humans), standard claims.

API keys: random bytes, base64-encoded; hashed before storage (bcrypt or
argon2id); header `Authorization: Bearer <key>`; look up by hash, attach user
to context.

Permission version check: on every request, after extracting the user from the
JWT, one indexed lookup `SELECT permission_version FROM users WHERE id = $1`;
mismatch with the token's `pv` → 401 with a specific error code so clients
refresh.

**Chunk 11 notes:** Delivered as `impl/auth` — `doc.go`, `context.go`,
`jwt.go`, `apikey.go`, `middleware.go` + tests. The middleware's two database
reads (the permission-version check and the API-key lookup) are injected as
`VersionLookup`/`APIKeyLookup` funcs, so the package is database-free and
fully unit-tested. JWT verification rejects any non-HMAC algorithm (the "alg"
confusion defence). A JWT is told apart from an API key by its two dots.

**Chunk 28 notes (wiring + the API-key hash, folded back per §B.0):**
- **API keys are SHA-256-hashed, not bcrypt.** The phase sketch said "bcrypt
  or argon2id", but a salted password hash cannot be looked up — and an API
  key is a 256-bit random token with nothing to brute-force. `apikey.go` now
  stores `sha256(key)`, so `APIKeyLookup` is one indexed query on
  `apikeys.key_hash`. Passwords keep bcrypt (the bootstrap admin password).
- **`cmd/server` installs the middleware** (`cmd/server/middleware.go`):
  `/query` runs observability → `Authenticator.Middleware` → rate limiting →
  gqlgen. `APIKeyLookup` is a raw query joining `apikeys`→`users`.
- **The JWT path is dormant in v1.** There is no token-issuing (login)
  endpoint and the `Users` table has no `permission_version` column, so
  `VersionLookup` is a stub returning 0 and no JWT is ever minted. Auth v1 is
  API-key based; a login endpoint + the `permission_version` column are the
  follow-up that activates the JWT path.

### Phase A11 — Audit middleware (hand-written) — ✅ Complete (Chunk 13)

Files: `internal/audit/doc.go`, `audit.go`, `audit_test.go`; `gen/migration`
emits the `audit_log` table.

```
audit_log (
  id           uuid pk,
  user_id      uuid references users(id),
  action       text not null,        -- "create_invoice", "update_invoice", ...
  resource_type text not null,
  resource_id  uuid,
  before_state jsonb,
  after_state  jsonb,
  ip_address   inet,
  user_agent   text,
  occurred_at  timestamptz default now()
) PARTITION BY RANGE (occurred_at);
```

Behavior: for every mutation on a `@audit` table, the before-state is captured
(the row is fetched first on update/delete), the mutation runs in a
transaction, the audit row with before/after JSON is written in the same
transaction, and both commit together. If the audit write fails, the whole
mutation fails — unaudited changes are not allowed.

**Chunk 13 notes (folded back per §B.0):**
- The audit "middleware" is, in practice, the generated per-resolver
  transaction. `gen/resolvers` emits, for an `@audit` table, create/update/
  delete that run in a `pgx.Tx` and call `audit.Write` on it; `internal/audit`
  is purely the row writer (one file, `audit.go`), not an HTTP middleware.
- `internal/audit.Write` runs a raw parameterized INSERT — `audit_log` is
  infrastructure, not a DSL table, so it never enters the sqlc-typed layer.
  The actor is read from the auth context; before/after are stored as JSON.
- `gen/migration` emits `audit_log` into the Atlas HCL (gated on ≥1 `@audit`
  table). It is **not** in `gen/queries`' `db/schema.sql` — no sqlc query
  touches it.
- **`audit_log` is a plain table, not partitioned.** Month partitioning, the
  partition-creation job (pg_cron), and the retention policy are deferred to
  the operational layer (with A16): a partitioned table is non-functional
  without an ongoing partition-creation job, so a plain table is the honest
  interim — functionally complete for the audit feature.
- `audit_log.user_id` carries **no foreign key** — audit history outlives a
  hard-deleted user. `ip_address`/`user_agent` are left NULL until request
  context is plumbed (the auth `User` does not carry them yet).
- Action strings are `<verb>_<table>` (e.g. `create_invoices`) — the lower-
  cased DSL table name, matching the permission resource name.

### Phase A12 — Rate limiting (hand-written) — ✅ Complete (Chunk 11)

Files: `internal/ratelimit/bucket.go`, `limiter.go`, `middleware.go`.

```go
type Bucket struct {
    capacity   float64    // max budget (ms per window)
    remaining  float64    // current remaining budget
    refillRate float64    // ms of budget per second
    lastRefill time.Time
    lastSeen   time.Time  // for eviction
    mu         sync.Mutex
}

type Limiter struct {
    buckets sync.Map  // user_id -> *Bucket
    config  Config
}
```

Charge flow: pre-query, refill by elapsed time; if `remaining <= 0`, reject
429. Run the query, measuring duration. Post-query, subtract duration (can go
negative). Eviction: a background goroutine every N minutes deletes buckets
with `lastSeen` past a threshold. Every query also runs under a hard context
timeout (configurable, default 30s).

**Chunk 11 notes:** Delivered as `internal/ratelimit` — `doc.go`, `bucket.go`,
`limiter.go`, `middleware.go` + tests. `bucket` is unexported — an
implementation detail of `Limiter`. The clock is injectable (`SetClock`) so
refill, deficit recovery, and idle eviction are tested without real sleeps;
`EvictIdle` is exported for tests, `RunEviction` is the background loop. The
middleware also bounds each request with the configurable hard timeout.

### Phase A13 — Event bus and subscriptions (hand-written) — ✅ Complete (Chunk 14)

Files: `internal/eventbus/doc.go`, `event.go`, `hub.go`, `listen.go`,
`eventbus_test.go`; `gen/graphql` emits `Subscription`/`ChangeEvent`;
`gen/resolvers` emits the subscription resolvers and the `NOTIFY` call.

Channel `events`, JSON payload:

```json
{
  "event_type": "invoice.created",
  "resource_type": "invoice",
  "resource_id": "...",
  "actor_user_id": "...",
  "group_id": "...",
  "occurred_at": "..."
}
```

Emission: every mutation, after success and inside the same transaction, calls
`NOTIFY events, '<json>'`; rollback rolls back the NOTIFY too.

Delivery: one LISTEN consumer goroutine per server instance; events fan out to
in-memory subscribers via Go channels; the generator emits one subscription
resolver per table (`invoicesChanged`, etc.). Transport is
GraphQL-over-WebSockets (gqlgen native). Permission filtering: before
delivering an event, run the same permission engine that gates queries; if the
client lacks read access, drop the event silently.

**Chunk 14 notes (folded back per §B.0):**
- `internal/eventbus` is three pieces: `Notify` (emits `select pg_notify` on
  the mutation's transaction — mirrors `audit.Write`), `Hub` (in-memory
  fan-out, keyed by resource type), `Listener` (the reconnecting `LISTEN`
  loop). The listener's connection is injected behind a `NotifyConn`
  interface, so the loop is unit-tested with no database.
- **Every mutation now runs in a transaction.** Chunk 13 left non-`@audit`
  mutations single-statement; transactional `NOTIFY` requires a transaction,
  so `gen/resolvers` was uniformized — every named CRUD function takes the
  transaction and emits its event on it; every resolver method wraps
  begin/commit/rollback. This also collapsed the audit/non-audit signature
  split. The event commits with the change (and the audit row) or not at all.
- The subscription resolver returns a Go channel gqlgen pumps over the
  WebSocket. A per-subscription goroutine re-checks the permission engine for
  *every* event and drops it silently on denial; it unsubscribes on context
  cancellation (client disconnect).
- **Backpressure is buffer-then-drop, not a 5s timer.** A subscriber's channel
  is buffered (32); a publish that would block drops the subscriber and closes
  its channel. Simpler than a per-send timer and bounds memory the same way.
- `ChangeEvent` carries mutation *metadata*, not the changed row — a client
  refetches the row if it wants the new state. `groupId` is populated for
  create/update on group-scoped tables (the row is in hand) and for `@audit`
  deletes (the pre-delete row is fetched); a non-`@audit` delete event omits
  it. Group-based subscription filtering is not yet implemented — the resolver
  filters by resource type and permission only.
- gqlgen's `NewDefaultServer` already registers the WebSocket transport, so
  `cmd/server` needed no transport change — only the `Hub` and the listener
  goroutine.

### Phase A14 — Transaction mutation — ✅ Complete (Chunk 13)

```graphql
input TransactionInput { operations: [OperationInput!]! }
input OperationInput { type: OperationType!  table: String!  data: JSON! }
type TransactionResult { results: [JSON!]!  success: Boolean! }
```

`gen/resolvers` emits a `Transaction` resolver that opens one transaction,
dispatches each operation through the shared CRUD path, commits if all succeed,
and rolls back if any fail. Permission checks run per operation.

**Chunk 13 notes (folded back per §B.0):**
- The capstone refactor that made this possible: each table's create/update/
  delete is now an unexported named function (`createUsers(ctx, q, …)`); the
  resolver methods **and** the transaction dispatcher both call it, so the CRUD
  logic is generated once. `@audit` tables' named functions also take the
  transaction (see A11).
- `dispatchOperation` is a generated `switch op.Table { switch op.Type }`. It
  authorizes the operation, decodes `op.Data` (the `JSON` scalar, an `any`)
  into the typed input via a `json.Marshal`/`Unmarshal` round-trip — no runtime
  reflection — then calls the named CRUD function on the shared transaction.
- `op.Table` is matched against the lower-cased table name. Update and delete
  operations carry their `id` inside `op.Data`; `operationID` extracts it (the
  typed update input ignores the extra `id` key).
- The resolver root gained a `Pool` field (a `txBeginner` interface, satisfied
  by `*pgxpool.Pool`) — audited mutations and the transaction mutation each
  open a `pgx.Tx`. `cmd/server` passes the pool.

### Phase A15 — Bootstrap migration and CLI — ✅ Complete (Chunk 21)

A generated seed creating: a root "system" group; a default admin user
(credentials via env/CLI); a "plugin" role; a "system_admin" role with full
permissions; the admin granted system_admin on the root group.

CLI: `./server bootstrap --admin-email x@y.com --admin-password-from-env ADMIN_PASSWORD`
— idempotent, safe to re-run.

Files: `gen/bootstrap/bootstrap.go` + `doc.go` + `bootstrap_test.go`; output
`generated/bootstrap/bootstrap.go`; `cmd/server/bootstrap.go` (the subcommand)
and a dispatch line in `cmd/server/main.go`.

**Chunk 21 notes (folded back per §B.0):**
- **It is a seed *function*, not a static SQL migration.** The admin password
  is runtime input (hashed with bcrypt), so a fixed migration cannot carry it.
  `gen/bootstrap` emits a `bootstrap` package whose `Run(ctx, db, Options)`
  performs the seed in one transaction. Like `gen/queries`' permission query,
  the emitted code is fixed text gated on the five permission tables — only
  the resource list (every table name) is schema-driven.
- **Idempotency is `INSERT ... WHERE NOT EXISTS` on a natural key**, not fixed
  UUIDs — no hardcoded ids, no UUID library. Each `ensure*` step looks the row
  up by its natural key (`groups.name`+`kind`, `users.email`, etc.) and
  inserts only when absent, so a re-run is a no-op.
- **"Full permissions" is enumerated, not a wildcard.** The permission engine
  matches `resource`/`action` exactly, so system_admin gets a `RolePermissions`
  allow row for every (table, action) pair. The actions are `read` and
  `write` — the vocabulary the generated resolvers actually authorize against
  (mutations → `write`, queries/subscriptions → `read`).
- **The CLI subcommand is hand-written**, in `cmd/server` (which is itself
  hand-written, not generated); the seed *logic* is the generated artifact.
  The password is read from an env var, never a flag, so it stays out of the
  shell history and process listing.
- Verified end to end against the Docker Postgres: a `tests/integration`
  `TestBootstrap` proves the seed rows, idempotency on a second run, and that
  the seeded admin resolves to an allow through the permission engine.

### Phase A16 — Backup and recovery (operational) — ✅ Complete (Chunk 22)

Operational infrastructure, not generated code; set up before production.

Files: `ops/wal-g.env.example`, `ops/postgresql.conf.snippet`,
`scripts/backup.sh`, `scripts/restore.sh`, `scripts/verify-recovery.sh`,
`docs/backup-recovery.md`, and `cmd/server/health.go` (the `/health/backup`
endpoint).

**Chunk 22 notes (folded back per §B.0):**
- The phase sketch listed four files plus the runbook; two more were added so
  the described behaviour is actually deliverable: `scripts/verify-recovery.sh`
  (the monthly recovery drill the cadence calls for) and `cmd/server/health.go`
  (the `/health/backup` endpoint). Both were described in the prose; only the
  file list omitted them.
- `/health/backup` reads `pg_stat_archiver` and is `503` until a WAL segment
  has been archived within five minutes — so on a dev database with archiving
  off it reports unhealthy, which is correct.
- `ops/wal-g.env.example` adds two variables beyond the sketch that WAL-G
  genuinely needs: `AWS_S3_FORCE_PATH_STYLE=true` (Backblaze requires
  path-style addressing) and `WALG_LIBSODIUM_KEY_TRANSFORM=hex` (so an
  `openssl rand -hex 32` key is decoded correctly).
- **Not exercisable here.** There is no WAL-G binary and no Backblaze account,
  so the scripts are verified only by `bash -n` and the config by review —
  A16 is, by design, infrastructure set up per deployment before production.

Postgres config: `wal_level = replica`, `archive_mode = on`,
`archive_command = 'wal-g wal-push %p'`, `archive_timeout = 60` (the RPO
floor), `max_wal_senders = 3`.

WAL-G against Backblaze B2's S3-compatible API: `WALG_S3_PREFIX`,
`AWS_ENDPOINT`, `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_REGION`,
`WALG_COMPRESSION_METHOD=lz4`, `WALG_DELTA_MAX_STEPS=6`, `WALG_LIBSODIUM_KEY`
(encryption at rest).

Cadence: nightly base backup via cron (`wal-g backup-push $PGDATA`); continuous
WAL archival via `archive_command`; keep 30 days of base backups. Health check:
`/health/backup` returns the most recently archived WAL timestamp; alert if it
falls >5 min behind. Runbook covers single-row recovery (PITR clone), full
recovery (restore base + recovery target), and verification. A monthly cron
spins up a recovery clone, checksums it, tears it down.

### Phase A17 — Testing infrastructure — ✅ Complete (Chunk 23)

Files: `tests/generator/golden_test.go` (the generator drift guard), the
`test-all` Makefile target, and `.github/workflows/codegen-ci.yml` (at the
garnish repo root).

**Chunk 23 notes (folded back per §B.0):**
- **Most of the sketched A17 already existed.** The phase was specced before
  Chunks 9/16/21 landed. By now `tests/integration/` covers the DB-backed
  end-to-end stack (db layer, permissions, resolvers, event bus, bootstrap),
  and the permission engine has `internal/permissions/{engine,abac}_test.go`
  plus `tests/integration/TestPermissionEngine`. The one genuine gap was a
  guard that the **checked-in `generated/` tree is not stale** — nothing
  asserted it matched the generators' current output.
- **`tests/generator/golden_test.go` is that guard.** It reruns
  `pipeline.Generate` on `schema/schema.dsl` and diffs every output against
  `generated/`; it runs inside `go test ./...`, so the drift check needs no
  CI-specific tooling. It covers the pipeline outputs only — the gqlgen and
  sqlc tool outputs are not golden-tested (they would need those CLIs).
- **`tests/permissions/scenarios_test.go` was not created** — superseded by
  the existing engine unit tests and `TestPermissionEngine`. Adding a parallel
  file would duplicate coverage.
- **`tests/integration/server_test.go` (HTTP-level end-to-end) was not
  created** — it is blocked: `cmd/server` has no authenticating middleware
  (the Chunk 12 follow-up), so an HTTP request carries no context user and the
  permission gate denies everything. The resolver-level integration tests
  inject the user directly; a true HTTP test lands once the middleware does.
- **CI uses the plain-`psql` schema path, not Atlas** — Atlas is unusable
  here (Chunk 16). The workflow has not been run (no CI runner in this
  environment); its steps are individually verified commands.

### Phase A18 — Observability — ✅ Complete (Chunks 24, 27)

Files: `internal/observability/{doc,logging,metrics,tracing}.go` +
`observability_test.go`; `cmd/server/dbtrace.go` (the pgx query tracer);
wiring in `cmd/server/main.go`; the resolver/permission spans emitted by
`gen/resolvers`.

**Chunk 24 notes (folded back per §B.0):**
- **The package is hand-written and stdlib-only** — `log/slog` plus
  `sync/atomic`, no metrics or tracing dependency. An `Observer` holds a JSON
  logger and a `Registry`; metrics are counters and timers exposed in
  Prometheus text format at `/metrics`; `tracing.go` is *in-process* spans
  (a trace id in the context, duration recorded + logged). Distributed
  tracing (OpenTelemetry) is deliberately out of scope — the server is
  single-instance (§B.3); the package doc says so.
- **Instrumentation was wired at the HTTP and DB boundaries**, where it costs
  no generator change: `cmd/server` wraps the GraphQL handler in the
  logging/timing middleware (`graphql_requests_total`, `graphql_errors_total`,
  the `graphql` latency timer) and attaches a pgx `QueryTracer` (`db_query`
  timer, `db_query_errors_total`). The middleware's status wrapper forwards
  `Hijack`/`Flush`, so the WebSocket subscription transport still works.
- **The pgx tracer lives in `cmd/server`, not `observability`** — it imports
  `pgx`, and keeping it out of the package preserves the package's
  stdlib-only invariant. `cmd/server` already depends on `pgx`.
**Chunk 27 notes (resolver + permission instrumentation, folded back):**
- **Resolver and permission timing went through the generator, not the
  engines.** `gen/resolvers` emits a `r.span(ctx, "resolver_<Name>")` with a
  deferred end at the top of every resolver method, and the prelude's
  `authorize` helper opens a `permission_resolve` span — so permission timing
  needed *no* change to `internal/permissions`. The `Resolver` prelude gained
  an `Observe *observability.Observer` field and a nil-safe `span` helper;
  with `Observe` unset (as the integration tests leave it) `span` is a no-op.
  `cmd/server` wires `Observe`.
- **Rate-limit metric — done in Chunk 28.** The rate-limit middleware was
  wired into `cmd/server` (once the auth middleware gave it a per-user key),
  and the observability HTTP middleware counts `graphql_ratelimited_total` on
  every 429. Audit-write-failure counting is still deferred — it needs
  `internal/audit` (or the generated named CRUD functions) to become
  `Observer`-aware, and it is low value (an audit failure already fails the
  whole mutation).
- **Deferred — the generator debug mode** (commented explanations beside
  generated code): a `cmd/generate` feature, unrelated to the runtime
  observability package; it travels better with a later generator pass.

### Phase A19 — Plugin SDK and documentation — ✅ Complete (Chunks 25–26)

Files: `docs/plugin-development.md`, `docs/permission-model.md`,
`docs/override-guide.md`, `examples/plugins/hello-world/` (`main.go` +
`README.md`). `docs/dsl-reference.md` already existed (Chunk 1).

**Chunk 25–26 notes (folded back per §B.0):**
- **There is no SDK *library*.** A plugin is a `Users` row of kind `plugin`
  with an API key that calls the GraphQL API over HTTP (§B.2) — it needs no
  codegen-provided client. The "SDK" is the documentation plus the
  `hello-world` example, which is stdlib-only and imports no generated code.
- **The override mechanism was fixed in Chunk 26.** Writing the override
  guide surfaced that the mechanism could not work as wired in Chunk 12:
  `ScanOverrides` returned only method *names* and `emit` left a pointer
  comment — a hole — so the generated file would not satisfy `ResolverRoot`;
  and an override placed in `impl/resolvers/` cannot itself compile, since a
  method on a `generated/graph` type must be declared in `package graph`. The
  resolution: an `impl/resolvers/` file is a **source fragment**, not a
  compiled package. `ScanOverrides` now parses each file and returns each
  resolver method's *source* (name→text); `emit` **injects** that source into
  `generated/graph/resolvers.go` in place of the method it would have emitted.
  The generated file therefore always compiles; the fragment under
  `impl/resolvers/` need not. This matches the §B.3 "generation gap" intent —
  see `docs/override-guide.md`.

## B.8 Build plan — Track B: the generation service (`garnish/codegen/cmd/genservice/`)

Wraps the generator as a Linux network service.

- **B1 — HTTP service — ✅ Complete (Chunk 15).** An authenticated endpoint
  accepting a DSL upload; validates the API key; runs the generator (Track A)
  on the uploaded DSL; responds with a generation status, error report, and
  the generated Go model files (`generated/models/`). Rejects malformed DSL
  with parser errors (file + line). API keys are admin-issued.
- **B2 — Build & host lifecycle — ✅ Complete (Chunk 16, Docker-verified).**
  Compile the generated server; provision and migrate Postgres; run the
  server; health-check it. Postgres runs in Docker (`ops/docker-compose.yml`);
  `tests/integration` proves the whole stack against it. The auto-redeploy
  *service* (genservice rebuilding and rehosting on each upload) is the
  remaining slice — see the Chunk 16 notes.

**Chunk 15 notes (folded back per §B.0):**
- The Track B service is its own command, `cmd/genservice/` — *not* `cmd/server/`.
  B.5 originally sketched both the generation service and the generated-server
  entrypoint in `cmd/server/`; they are two distinct programs (two `main`s),
  so the layout is corrected: `cmd/server/` is the generated server,
  `cmd/genservice/` is the generation service.
- `gen/pipeline.Generate(schema, overrideDir)` is the single place that lists
  the seven generators. Both `cmd/generate` (writes files to disk) and
  `internal/genservice` (returns them over HTTP) call it — no drift.
- `internal/genservice` holds the handler; `POST /generate` only. Auth is a
  single admin key (`CODEGEN_API_KEY`), checked as a Bearer token with a
  constant-time compare; the service refuses to start without it. The body is
  the raw DSL text (capped at 1 MiB). A parser error is a 400 with the
  `file:line` message; a generator error is a 500.
- The response carries only the `models/` files — what garnish binds to. The
  service runs the *full* pipeline (so a DSL that breaks any generator is
  caught) but returns the model subset; the rest is for B2's build step.

**Chunk 16 notes (folded back per §B.0):**
- B2 was verified end to end against a Dockerized Postgres 16 — the first time
  the schema, the sqlc query layer, the permission engine, the resolvers, and
  the event bus ran against a real database. `ops/docker-compose.yml` defines
  the container; a `Makefile` captures the `generate` / `db-up` / `migrate` /
  `build` / `run` / `integration` steps.
- `tests/integration` is a new package: four tests (DB layer, permission
  engine, resolver CRUD, LISTEN/NOTIFY event bus), each skipped unless
  `DATABASE_URL` is set, so `go test ./...` stays DB-free for CI. This brings
  forward a slice of A17.
- **Bug fixed:** `ResolvePermissions` filtered on `mg.path @> @target_path`,
  but the resolvers' `authorize` passes an *empty* target path (resource-
  instance/ltree scoping is deferred), and `@>` against an empty ltree matches
  nothing — so RBAC denied every request. The query now treats an empty target
  path as unscoped (`@target_path::text = '' OR mg.path @> @target_path`); the
  integration test's allow-cases are the regression test.
- **Atlas is unusable in this environment.** Both the pre-installed dev build
  and a fresh `go install ariga.io/atlas/cmd/atlas@latest` fail to inspect
  Postgres 16.14 with `postgres: unexpected number of rows: 1` — an Atlas
  tooling bug, independent of the generated HCL. B2's migration therefore uses
  the plain SQL DDL (`generated/db/schema.sql`), which applies cleanly. The
  Atlas HCL remains the declarative-diff artifact for when Atlas works again.
- **Deferred:** `schema.sql` omits `audit_log` and indexes (they live only in
  the Atlas HCL), so a deployed server doing *audited* mutations needs them
  added to the SQL path — the integration test stays on non-`@audit` tables.
  `cmd/server` still lacks the auth middleware, so HTTP-level CRUD is gated;
  the integration test calls resolvers directly with a context user. The
  auto-redeploy service (genservice building and rehosting on each upload) is
  the remaining B2 slice.

## B.9 Build plan — Track C: the garnish connector (Windows side)

Lives in the garnish module.

- **C1 — Extend the domain model** *(re-sequenced — travels with its UI).*
  garnish's `TableField` is shared by Table/BlobNode/Series/File and is
  referenced across ~14 files (persistence, cloning, round-trip tests). The
  DSL-only attributes — the `TableField` flags (`Unique, Default, Check,
  Filterable, Sortable, ABACTarget, Hidden`), `Reference` FK column naming, the
  `@scoped`/`@audit`/`@permissions` directives, and enums — have no designer UI
  to author them. Adding the struct fields ahead of that UI would leave dead
  model surface (violating garnish's YAGNI / no-dead-controls rules), so C1 is
  deferred: each attribute lands together with the inspector control that edits
  it. Nullability and the primary key are already handled by C2 without a model
  change.
- **C2 — `internal/project/dslemit/` — ✅ Complete (Chunk 6).** `Emit(doc)`
  converts a `project.Document` into DSL text — pure, deterministic,
  byte-stable. Built emitter-first against garnish's current model: per table
  it emits a synthesized `id uuid pk default(gen_random_uuid())`, one field per
  `TableField` (Go type → DSL type; nullable unless a `required` validator), a
  foreign-key column per `Reference` between two emitted tables, and
  `@timestamps`. Tables are sorted by name; reserved table names and references
  to non-table nodes are skipped. garnish does not import the codegen module
  (§B.5), so the contract is verified out-of-band: the emitted DSL is fed
  through the codegen parser, which parses, validates, and drives the full
  generator. **Chunk 6 notes (folded back per §B.0):**
  - Only `doc.Tables` map to the DSL — Blobs/Files/Series have no SQL-table
    form and are skipped.
  - `@scoped` is **not** emitted: it requires a `group_id` FK to a Groups
    table, which garnish's `Tenant` model does not yet provide. Mapping
    `Tenant`→`@scoped` is part of C1.
  - Field and table names are emitted verbatim (they are already valid DSL
    identifiers); snake_case normalization is deferred.
- **C3 — `internal/project/connector/` — ✅ Complete (Chunk 17).** The HTTP
  client of the B1 generation service. `Generate(ctx, cfg, dsl, progress)`
  POSTs the DSL text to `<serverURL>/generate` with the API key as a Bearer
  token and returns the generated Go model files keyed by path; a parser
  error, a rejected key, or a generator failure all come back as a Go error
  carrying the server's message. `LoadConfig(projectDir)` reads the
  per-project settings file. `net/http`/`encoding/json` are stdlib — no new
  garnish dependency. **Chunk 17 notes (folded back per §B.0):**
  - **Config is JSON, not a Go-source file.** The phase sketch offered either
    `.garnish-codegen.json` or a `configs/` Go file parsed with `go/parser`
    (the `themeconfig` pattern). JSON won: a connector config is two opaque
    strings with no Go literals to evaluate, so `go/parser` would be ceremony.
    `themeconfig` needs it because a theme file carries `color.RGBA{…}`
    literals; this file does not. `LoadConfig` reads `<projectDir>/`
    `.garnish-codegen.json`, trims a trailing slash off `serverURL`, and
    rejects an empty `serverURL`/`apiKey`; a missing file is an error wrapping
    `os.ErrNotExist` so a caller can tell "not configured" from "malformed".
  - **No endpoint URL in the response yet.** The phase sketch had the
    connector receive "status / endpoint / model files", but B1's
    `genservice.Response` carries only `{status, error, models}` — the
    build-and-host slice that would return a live endpoint URL is unbuilt (see
    the B2 notes). `connector.Result` is `{Models}` only; the endpoint field
    lands with that slice.
  - **The connector takes raw DSL `[]byte`, not a `project.Document`.** It is
    pure transport — it does not import `dslemit`. C4's wire-in composes
    `dslemit.Emit(doc)` → `connector.Generate(...)`.
  - **Progress is a `func(string)` callback, not a `Publisher`.** The
    connector must not import `pages` (that would invert the dependency), so
    `Generate` reports progress through an injected callback. C4 wires it to
    `Designer.statusChanged.Publish`.
- **C4a — Connector wire-in — ✅ Complete (Chunk 18).** `pages` gained a
  `Generate Server` command (`codegen.generate`) and `Designer.GenerateServer`:
  emit the schema with `dslemit.Emit`, ship it through the C3 `connector`,
  write the returned model files into the project. `writeModelFiles` writes
  each file atomically and rejects any path that escapes the project root —
  the generation service is per-project but its output still crosses a trust
  boundary. The command self-reports (no dead control) when there is no
  canvas, the project is unsaved, or `.garnish-codegen.json` is absent.
  **Chunk 18 notes (folded back per §B.0):**
  - The command runs the network call **synchronously** on the UI thread.
    Generation (B1) is sub-second, so this is the honest v1; an async
    job + UI-thread-safe progress is deferred until it is a real problem.
  - The wire-in could not be exercised end to end — no generation service is
    deployed — so only `writeModelFiles` (the part not needing a server) is
    unit-tested. A live round-trip is the same gate that unblocks retirement.
- **C4b — The GraphQL `DataSource` — ✅ Complete (Chunks 19–20).** How
  garnish widgets consume the hosted backend. This **resolves §B.11 open
  question #7:** garnish's widget layer issues GraphQL itself — the server
  returns no typed Go client, and widgets do not bind to plain structs
  directly. The seam is glimmer's `lists.DataSource` (`glimmer/lists/source.go`),
  whose own doc names "a consumer-written GraphQL source" as its second
  intended implementation (alongside the shipped in-memory `SliceSource[T]`).
  The new top-level `gqlsource` package is that source. **Chunk 19 notes
  (folded back per §B.0):**
  - **It is a generic, hand-written package** — `example.com/garnish/gqlsource`,
    a top-level (public, built-app-importable) package, parallel to `widgets`.
    One implementation serves every schema: `Config` carries the connection
    query name, the column→field mapping, the endpoint, and the API key.
    Nothing is schema-specific enough to generate per-project.
  - **`Children` is a forward-cursor stream** — every `Page` reports
    `Total == -1`. A Relay backend can only page forward by `endCursor`, so
    the source takes `lists.Page`'s streaming path: it keeps the cursor
    internally, `offset == 0` restarts, and an exhausted stream skips the
    fetch. The earlier "or a real `totalCount`" option was dropped — it would
    let the widget request a random window the cursor cannot serve.
  - **Rows carry text cells.** `buildRow` maps a GraphQL node to a
    `lists.Row`: the `id` is the `RowKey`, and each configured field becomes a
    `display.Label` cell. Richer cell widgets keyed off `TreeColumn.CellType`
    are a later enhancement.
  - **The subscription feed lands in Chunk 20** (notes below).
  - **Verified by unit test only.** Like the C3 connector, there is no live
    generation server, so the source is proven against an httptest GraphQL
    stub (paging, cursors, GraphQL/HTTP errors, the Bearer header).

  **Chunk 20 notes (the subscription feed, folded back per §B.0):**
  - **`Source.Watch(ctx)`** holds a GraphQL subscription open and republishes
    every backend change to `Changes()`. It blocks and reconnects, so a
    caller runs it in a goroutine; `ctx` cancellation stops it.
  - **The WebSocket client is hand-rolled on the `net` stdlib** —
    `gqlsource/websocket.go` does the RFC 6455 upgrade handshake and frame
    masking/coding; `subscribe.go` speaks the `graphql-transport-ws`
    subprotocol (`connection_init`/`ack`, `subscribe`, `next`/`ping`/
    `complete`). No WebSocket dependency was added — garnish stays
    stdlib-only. **It is native-only by design:** a raw socket has no
    browser equivalent, so a wasm build needs a separate transport (an
    explicitly accepted limitation, not an oversight).
  - **Every change event becomes a coarse `ChangeReload`.** A `ChangeEvent`
    carries only mutation metadata (not the row), so the source cannot
    compute a precise insert/update delta — `lists` sanctions `ChangeReload`
    for exactly this. Per-event coalescing/debounce is a later enhancement.
  - **`Changes` is published from the `Watch` goroutine.** The `lists`
    `DataSource` doc anticipates a background GraphQL source, so the Tree
    adapter is assumed to tolerate it; if `core.Publisher` needs
    goroutine-safety hardening that is a glimmer-side follow-up, not C4b.
- **C4c — Retirement.** Retire `serveremit/` and the local half of `modelemit/`
  once the remote path is proven against a live generation service.

## B.10 Build order

Chunks done: Chunk 1 = A0+A1; Chunk 2 = A3; Chunk 3 = A5; Chunk 4 = A2;
Chunk 5 = A4; Chunk 6 = C2; Chunk 7 = A6; Chunk 8 = A7; Chunk 9 = A8;
Chunk 10 = A9; Chunk 11 = A12+A10; Chunk 12 = the resolver-layer capstone;
Chunk 13 = A14+A11; Chunk 14 = A13; Chunk 15 = B1; Chunk 16 = B2;
Chunk 17 = C3; Chunk 18 = C4a; Chunk 19 = C4b (query side); Chunk 20 = C4b
(subscription feed); Chunk 21 = A15; Chunk 22 = A16; Chunk 23 = A17;
Chunk 24 = A18; Chunk 25 = A19; Chunk 26 = the override-mechanism fix;
Chunk 27 = the A18 resolver/permission instrumentation; Chunk 28 = the
server's auth + rate-limit request chain. Each later chunk is planned
separately. The sqlc CLI is installed; gqlgen runs via `go run` (pinned by
`tools.go`); Atlas is currently broken (Chunk 16 notes). Track B is complete;
Track C is done bar C4c (retirement); **Track A (A0–A19) is complete** and the
server's request chain is wired. The open items are all gated or out of
scope: C4c (needs a deployed service), the B2 build-and-host orchestration
service, the generator debug mode, the audit-write-failure metric, and the
JWT login endpoint + `permission_version` column.

1. A0–A1 — skeleton, parser, IR, validation (**Chunk 1, done**).
2. A3 — Go model generation (**Chunk 2, done**).
3. A5 — GraphQL SDL generation (**Chunk 3, done**).
4. A2 — Atlas migration generation (**Chunk 4, done**).
5. A4 — sqlc query generation (**Chunk 5, done**).
6. C2 — DSL emitter (`dslemit`), emitter-first (**Chunk 6, done**). C1
   (domain-model extension) is re-sequenced to land with the designer UI.
7. A6–A8 — gqlgen wiring (**A6, Chunk 7**), DataLoaders (**A7, Chunk 8**),
   permission engine (**A8, Chunk 9**), then the resolver-layer capstone
   tying gqlgen, the engine, and the sqlc queries into compiling resolvers
   (**Chunk 12**).
8. A9–A14 — ltree (**A9, Chunk 10**), auth + rate limiting (**A10, A12,
   Chunk 11**), transaction mutation + audit (**A14, A11, Chunk 13**), event
   bus (**A13, Chunk 14**). The A9–A14 engine group is complete.
9. B1–B2 — generation service: HTTP service (**B1, Chunk 15**), build & host
   (**B2, Chunk 16**, Docker-verified).
10. C3–C4 — connector client (**C3, Chunk 17**); Designer wire-in (**C4a,
    Chunk 18**); the GraphQL `DataSource` query side (**C4b, Chunk 19**) and
    subscription feed (**C4b, Chunk 20**); retire `serveremit/` (**C4c, next**,
    gated on a proven live round-trip).
11. A15–A19 — bootstrap (**A15, Chunk 21**); backup/recovery (**A16,
    Chunk 22**); testing infrastructure (**A17, Chunk 23**); observability
    (**A18, Chunks 24 + 27**); plugin SDK + docs (**A19, Chunks 25–26**, the
    override mechanism fixed in Chunk 26).

A2–A8 produce a working CRUD server with relations; A9–A14 make it a real
multi-tenant system; A16 (backup/recovery) must precede any production
deployment.

## B.11 Resolved design questions

1. **Subtree moves** — not in v1; `parent_id` immutable.
2. **Deletion model** — hard DELETE everywhere; durability via WAL-G + PITR;
   the audit log provides application-level history.
3. **Plugin signup** — admin-issued API keys only; no self-service signup.
4. **Subscriptions** — real-time GraphQL subscriptions are in v1.
5. **Scaling** — single-instance; in-memory caching and rate limiting suffice.
6. **Project placement** — `garnish/codegen/`, a nested Go module in the
   garnish repo (keeps the heavy toolchain out of garnish's Windows build).
7. **Server output** — the server builds and hosts the generated server on
   Linux, and returns the generated Go model files to garnish for widget
   binding. **Resolved (Chunk 18):** garnish's widget layer issues GraphQL
   itself, through a generic `lists.DataSource` implementation (Track C4b); the
   server returns *no* typed Go GraphQL client. The `DataSource` seam already
   models windowed async fetch, Relay cursor paging, schema-driven columns, and
   subscription-fed change events — adding a generated client would duplicate
   it.

## B.12 Reminders for the implementer

- Generated code lives in `generated/` and is never hand-edited; the generator
  emits a "DO NOT EDIT" header in every file.
- The override mechanism uses Go AST scanning of `impl/` — `go/parser` +
  `go/ast`, not regex.
- All generated SQL is parameterized — no string interpolation of values.
- All generated GraphQL resolvers call the permission engine before any work.
- Generator output is deterministic — same input → byte-identical output
  (sorted iteration over maps).
- Run `gofmt`/`goimports` on every generated Go file before writing it.
- The DSL grammar is a two-sided contract: keep `docs/dsl-reference.md`, the
  parser (A1), and the garnish emitter (C2) in sync via a shared `.dsl` corpus.
