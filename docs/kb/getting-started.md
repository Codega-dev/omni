# Getting started

This is a runnable quickstart: a schema, a booted server, and a first query and
mutation against it. It assumes Postgres is reachable and the `omni` binary
builds. Everything below is the real flag and key names — nothing invented.

## 1. The minimal configuration

omni reads configuration only from ini files: `/etc/omni/omni.ini` in
production; in a checkout, `configs/omni.local.ini` (yours, gitignored), then
`configs/omni.dev.ini` (committed dev values), then `configs/omni.ini`.
Environment variables never configure it, and never carry secrets either:
secrets come from the secrets file, which in development is `.env`. The settings that matter locally:

- **`DATABASE_URL`** — the Postgres DSN. `configs/omni.dev.ini` selects the
  stock local Postgres from `scripts/dev-setup.sh`
  (`postgres://postgres:postgres@localhost:5432/omni`). Anything else goes in
  `configs/omni.local.ini`, its password as `PGPASSWORD` in `.env`.
- **`OMNI_SCHEMA_DIR`** — the directory the engine loads the schema from at
  startup. Required; `configs/omni.ini` sets it to `schema`.
- **`PORT`** — defaults to `8080`.

One credential is useful in dev:

- **Your own API key** — mint one with `omni apikey ...` after signing in,
  and use it for data-plane traffic and the `/schema/plan`,
  `/schema/apply`, and `/schema/describe` endpoints (a system admin's
  credential passes the operator gate). Handy for poking at a fresh
  database. Put it in `.env` as `OMNI_API_KEY`:

```sh
OMNI_API_KEY=<your-key>
```

## 2. A tiny schema

Put this in `schema/quickstart.dsl` (any `.dsl` file under `OMNI_SCHEMA_DIR`).
Every token here is real DSL the parser accepts — see [Schema
DSL](schema-dsl.md) for the full vocabulary.

```
table Authors {
  id    uuid  pk  default(gen_random_uuid())
  name  text      filter                     "Display name"
  @timestamps
}

table Notes {
  id         uuid  pk  default(gen_random_uuid())
  author_id  uuid      ->Authors.id
  title      text      filter sort           "Note title"
  body       text  ?                          "Optional body"
  @timestamps
}
```

What this gives you, without another line written:

- queries `authors` / `notes` (each with `filter`, `orderBy`, `limit`,
  `offset`) and `authorsByID` / `notesByID`;
- mutations `createAuthors` / `updateAuthors` / `deleteAuthors` and the same
  for `Notes`, plus bulk and aggregate variants;
- `created_at` / `updated_at` managed for you (`@timestamps`);
- a `notes.author` relation resolved from the `->Authors.id` foreign key.

These tables are deliberately **not** `@scoped`, so the first query works
without setting up groups. Add `@scoped` (and a `group_id ->Groups.id` field)
when you want default-deny multi-tenant isolation — see [Permissions &
scoping](permissions-and-scoping.md).

## 3. Boot the server

Build and run the binary from `./cmd/omni`:

```sh
go build -o omni ./cmd/omni
./omni
```

On a fresh database, seed the framework's auth tables first — this is
idempotent, so it is safe to re-run:

```sh
./omni bootstrap
```

A fresh server has no users. Name the first operator from the host —
install, start, grant, sign in:

```sh
./omni admin grant --email you@yourdomain
```

A sign-in method (an identity provider connection) must be configured for
the operator to sign in. See
[Auth & identity](auth-and-identity.md#operators) for what the command does
in each case, and [Deployment](deployment.md#when-the-first-sign-in-answers-internal-error)
for why the first sign-in through the auth plugin fails until that plugin is approved.

When it starts, the server logs the routes it is serving:

```
server starting  port=8080 query=/query subscriptions=/subscriptions metrics=/metrics schema_dir=./schema
```

The pool doesn't dial Postgres until the first query, so the process starts
even if the database is briefly unreachable — the first request is where a
connection problem surfaces.

## 4. Your first query and mutation

Requests go to `POST /query` as JSON shaped `{"query": "...", "variables":
{...}}`, with the caller's credential in an `Authorization: Bearer …` header.

For a real user credential, mint an API key for an existing user (the email
must already exist in `users`):

```sh
./omni apikey --email you@example.com --name dev
# apikey: issued key for you@example.com — store it now, it is not recoverable:
# omni_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx
```

In a fresh dev setup it's often quicker to use the operator token from step 1
as the bearer — it authenticates without a user row. Either way, the header is
the same shape; substitute your token:

```sh
curl -s http://localhost:8080/query \
  -H 'Authorization: Bearer dev-operator-token' \
  -H 'Content-Type: application/json' \
  -d '{"query":"mutation { createAuthors(input: { name: \"Ada\" }) { id name } }"}'
```

Response:

```json
{
  "data": {
    "createAuthors": {
      "id": "5b1c…",
      "name": "Ada"
    }
  }
}
```

Then read it back, traversing the relation:

```sh
curl -s http://localhost:8080/query \
  -H 'Authorization: Bearer dev-operator-token' \
  -H 'Content-Type: application/json' \
  -d '{"query":"{ authors(filter: { name: \"Ada\" }) { id name notes { title } } }"}'
```

```json
{
  "data": {
    "authors": [
      { "id": "5b1c…", "name": "Ada", "notes": [] }
    ]
  }
}
```

GraphQL errors come back in the standard `{"errors": [...]}` array alongside
(or instead of) `data` — a `200` with an `errors` array means the request was
served but the operation failed, so check both fields.

## 5. The dev loop

For plugin work, boot with `omni dev` instead of running the bare binary:
every checked-out plugin (each `plugins/<name>/` with a `go.mod` or a
`plugin.json`) starts under the supervisor with one Ctrl-C stopping the
whole stack. Edit a plugin's sources and it rebuilds and restarts by
itself, then re-registers with the server — no `go run`, no Restart
click on the plugins page. See [Plugins](plugins.md) for the optional
`plugin.json` dev manifest (non-Go builds) and the Go convention that
needs none.

## What to read next

- [Schema DSL](schema-dsl.md) — every type, modifier, and directive.
- [Architecture](architecture.md) — what your query actually goes through.
- [Permissions & scoping](permissions-and-scoping.md) — making tables
  multi-tenant and default-deny.
- [Schema management](schema-management.md) — evolving the schema on a live
  server.
