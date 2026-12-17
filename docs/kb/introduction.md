# Introduction to omni

omni is a backend you configure instead of code. You describe your domain as a set
of tables in a compact schema DSL, and omni stands up a complete GraphQL API over
Postgres to match — no resolvers, no controllers, no ORM wiring written by hand.

Point it at a database, give it a schema, and it serves:

- **Queries** for every table, with typed filtering, ordering, pagination, and
  relation traversal.
- **Mutations** — create, update, delete, and bulk variants — with validation.
- **Subscriptions** over WebSocket for realtime, plus an eventbus and ephemeral
  pub/sub.
- **Aggregates and time-series** for reporting.
- **Auth** via API keys and OIDC SSO, **multi-tenant permissions** that default to
  deny, **file storage** across pluggable backends, and a **plugin system** for the
  logic that doesn't belong in a schema.

The schema is the source of truth. omni parses the DSL into an intermediate
representation, builds a GraphQL schema from it at startup, and rebuilds it in place
when the schema changes — no restart, no regeneration step in your build.

## The shape of it

```
schema.dsl  ──parse──▶  IR  ──build──▶  GraphQL schema  ──serve──▶  HTTP / WebSocket
                                              │
                                              ▼
                                          Postgres
```

A table like this:

```
table Notes {
  id        uuid  pk  default(gen_random_uuid())
  group_id  uuid      ->Groups.id
  title     text      filter
  body      text
  @scoped
  @timestamps
}
```

gives you `notes` (filterable, ordered, paginated), `createNotes` /
`updateNotes` / `deleteNotes`, a `notes` subscription, automatic `created_at` /
`updated_at`, and group-scoped access control — without another line written.

## Who talks to omni

omni is BSD-3 licensed and serves two audiences:

- **garnish** — the WYSIWYG designer, and omni's primary consumer. It talks to omni
  entirely over HTTP: it plans and applies schema changes, describes the schema,
  and runs queries, mutations, and subscriptions. garnish owns the application; omni
  owns the data plane.
- **plugin authors** — when behavior genuinely can't be expressed as a schema (a
  git backend, a search index, an AI call), a plugin supplies it. Plugins run as
  separate processes and reach omni over a reverse-RPC channel; the server gives
  them the caller's identity, group memberships, and billing quota.

Both are first-class throughout this documentation.

## What omni is not

omni is **not** your application. It holds no business logic, no product concepts,
no per-customer special cases — by design. That principle, *the server stays dumb*,
shapes everything else, and it is the first thing to understand: see
[Philosophy](philosophy.md).

## What to read next

- **[Philosophy](philosophy.md)** — the design bets behind omni.
- **[Architecture](architecture.md)** — how the DSL becomes a running API.
- **[Getting started](getting-started.md)** — a schema and a query, end to end.
