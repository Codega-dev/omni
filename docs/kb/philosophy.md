# Philosophy

omni makes a few deliberate bets. The first one governs all the others.

## The server stays dumb

omni is a generic engine. It knows about tables, fields, relations, scoping, and
storage — it knows **nothing** about your application. There is no business logic in
the server, no product concept, no per-customer branch, no "if this is a Note,
do X." There never should be.

This is omni's version of glimmer's *no leaky abstractions*: the framework holds no
knowledge of its consumers. Domain intelligence lives in exactly three places, none
of which is the server's Go code:

- **The schema** — your tables, types, directives, and validation rules declare what
  your domain *is*. This is where structure and constraints belong.
- **Plugins** — behavior that can't be declared (a git backend, a search index, an
  AI call, a custom workflow) runs as a separate process and talks to omni over
  reverse-RPC. The plugin is smart; omni just routes to it.
- **The consumer** — garnish (or any client) owns the application: what the screens
  are, what the workflows mean, what the product does.

When you feel the urge to teach the server about a specific table or a specific
product rule, that's the smell. The answer is a new directive that's *generic*
(every table can use it), a validation rule, a hook that applies by shape not by
name, or a plugin — never a special case keyed on a table or value. A built-in
behavior earns its place only if it applies by structure: "every table with a
self-referencing `parent_id` and a `path ltree` gets a materialized path" is fair;
"the Notes table gets X" is not.

Keeping the server dumb is what lets the schema be the source of truth, lets the
engine hot-reload any schema, and lets one binary serve any application.

## The schema is the single source of truth

There is no separate model layer, no migration scripts you hand-maintain, no
generated code checked into a repo. The DSL *is* the definition. omni parses it into
an IR, builds the GraphQL schema and the SQL from that IR, and — through the schema
endpoints — plans and applies the database changes to match. Change the schema and
the API, the database, and the validation all move together.

## Declarative over hand-written

A behavior you can declare is a behavior you can't get wrong twice. Filtering,
ordering, pagination, relations, timestamps, soft scoping, file upload flows — these
are generated from the schema, identically, for every table. Hand-written resolvers
are reserved for the genuinely bespoke, and those live in plugins, outside the
engine.

## Default-deny and multi-tenant by design

Access control is not an afterthought bolted onto queries. A `@scoped` table is
closed by default: a caller sees only rows in their groups, and an unauthenticated
request sees nothing. Scoping is enforced in the engine's hooks — on lists, on
single-row reads, on creates, updates, and deletes — so there is no resolver path
that forgets to check. See [Permissions & scoping](permissions-and-scoping.md).

## Delegate auth; never store passwords

omni authenticates callers but does not store passwords. Identity comes from OIDC
providers (SSO), from minted API keys, and from signed JWTs. There is no
email-and-password table and there never will be — credential handling is delegated
to identity providers that specialize in it. See [Auth & identity](auth-and-identity.md).

## One self-migrating binary

omni ships as a single binary that, on boot, brings the database up to match its
schema and starts serving. No separate migration tool to run in lockstep, no
orchestration of app-vs-db versions. This is what makes the appliance deployment
model — one RPM, one systemd unit, one deploy command — work. See
[Deployment](deployment.md) and [Schema management](schema-management.md).

## Pluggable, not monolithic

The places omni must reach the outside world — object storage, identity providers,
custom behavior — are seams, not hardcoded choices. Storage is an adapter interface
(Backblaze, S3, local disk, and more); auth is provider-pluggable; behavior is
plugin-pluggable. The core stays small and generic; the specifics plug in.

## See also

- [Introduction](introduction.md) — what omni is and who uses it.
- [Architecture](architecture.md) — how these bets are realized in the pipeline.
- [Plugins](plugins.md) — where the smarts go when the schema can't express them.
