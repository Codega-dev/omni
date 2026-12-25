# omni knowledge base

omni is a schema-driven GraphQL backend. You declare your domain as tables in a
small DSL, and omni serves a complete GraphQL API over Postgres — queries with
filtering and relations, mutations, realtime subscriptions, aggregates, auth,
multi-tenant permissions, file storage, and a plugin system — with no
hand-written resolvers.

This is the official documentation for omni. It is written for the two audiences
that work with the server: **garnish** (the primary consumer, which talks to omni
over HTTP) and **plugin authors** (who extend it). These pages reference
omni's internal packages directly. omni is BSD-3 licensed.

Read the orientation pages first; the rest is reference you can dip into.

## Orientation

- **[Ecosystem primer](../../../garnish/docs/kb/garnish.md)** — garnish's `garnish.md`: the repositories in the ecosystem and where each question is answered. Read it first.
- **[Introduction](introduction.md)** — what omni is, what it generates, who talks
  to it.
- **[Philosophy](philosophy.md)** — the design bets, starting with the one that
  governs everything: the server stays dumb.
- **[Architecture](architecture.md)** — DSL → IR → engine → GraphQL schema, the
  request chain, and hot-reload.
- **[Getting started](getting-started.md)** — write a tiny schema, boot the server,
  run your first query.

## The schema

- **[Schema DSL](schema-dsl.md)** — tables, fields, directives, validation, grammar.
- **[Types & scalars](types-and-scalars.md)** — the type system and its GraphQL
  scalar mapping.
- **[Relations & hierarchies](relations-and-hierarchies.md)** — foreign keys,
  self-referencing trees, and auto-managed ltree paths.
- **[Directives](directives.md)** — the modifiers that change a table's behavior.
- **[Plugin-owned schema](plugin-schema.md)** — fragments, ownership rules, and
  the proposal flow for plugin vocabulary.

## The generated API

- **[Queries & filtering](queries-and-filtering.md)** — generated queries, filter
  operators, ordering, pagination.
- **[Mutations](mutations.md)** — create / update / delete, bulk, input shapes.
- **[Aggregates & series](aggregates-and-series.md)** — aggregates and time-series.
- **[Subscriptions & events](subscriptions-and-events.md)** — realtime over
  WebSocket, the eventbus, ephemeral pub/sub.

## Runtime guarantees

- **[Hooks & lifecycle](hooks-and-lifecycle.md)** — the hook system and the
  built-in hooks.
- **[Permissions & scoping](permissions-and-scoping.md)** — default-deny, groups,
  ACLs, the permission engine.
- **[Row access](row-access.md)** — `_access`: what the caller may change on one row as it is stored.
- **[Access explain](access-explain.md)** — `POST /access/explain`: why the engine allows or refuses a user an action in a group.
- **[Auth & identity](auth-and-identity.md)** — API keys, OIDC SSO, JWTs, no
  password storage.
- **[Adding people](access-add-people.md)** — `POST /access/add-people`: add
  members and invites in one call, who may call, every step kind.
- **[Identity sources](plugins/auth/identity-sources.md)** — connection
  versus driver, the connection settings, Vault end to end, secrets
  through Vault Agent.
- **[Quotas & rate limits](quotas-and-rate-limits.md)** — per-user billing quotas,
  usage accounting, request rate limiting.
- **[Audit trail](audit-trail.md)** — the server-owned compliance trail: what
  change is tracked, how, and how long it is kept.
- **[Files & storage](files-and-storage.md)** — file blocks, storage adapters,
  presigned transfer, the `/files/` route.
- **[Plugins](plugins.md)** — the plugin model, the SDK, and reverse-RPC.
- **[Writing your first plugin](plugin-authoring.md)** — the path through
  plugin authorship, in the order a newcomer meets things.
- **[Search](plugins/search/search.md)** — hybrid retrieval: collections, chunking by source
  type, freshness, and the webcorpus convention.
- **[Relay](plugins/relay/relay.md)** — durable background work: delayed jobs, cron
  schedules, and table-event subscriptions over one at-least-once queue.
- **[Chat transcription](plugins/chat/chat.md#transcription)** — speech-to-text in the
  chat plugin: one inline WAV in, one verbatim transcript out.
- **[Plugin context pages](plugins/index.md)** — one page per plugin:
  accounting, chat, git, notify, wiki, and the worked examples.
- **[Core plugins roadmap](core-plugins-roadmap.md)** — which shared
  infrastructure becomes a core plugin, in what order, and what stays
  product-level.

## Operations

- **[Schema management](schema-management.md)** — schema-over-HTTP, self-migration,
  hot-reload.
- **[Configuration](configuration.md)** — environment and ini configuration.
- **[Deployment](deployment.md)** — the appliance model and the Docker Compose path for self-hosting.
- **[Web apps](web-apps.md)** — versioned web app publishing: the live pointer, `POST /apps/publish`, how `/` serves the main app, and group apps on their own hosts.
- **[Backup & recovery](backup-and-recovery.md)** — the backup strategy and restore
  drills.
- **[Agent entry files](agent-entry-files.md)** — `CLAUDE.md` and `AGENTS.md` are pointers into this kb, kept so by `TestClaudeMdIsAPointer`.

## Domains

- **[Tickets](tickets.md)** — work items with templated workflows, custom fields,
  hierarchy, and links: how they're modeled and how teams use them.
- **[Notifications](notifications.md)** — the per-recipient in-app feed: who may
  create what, the broadcast fan-out, and the button URL.

## Integration

- **[Integrating with omni](integrating-with-omni.md)** — how garnish talks to omni
  over HTTP.
- **[MCP](mcp.md)** — omni as a datastore for AI clients: `POST /mcp`, the six tools,
  the DSL reference resources, and attribution in the audit trail.
- **[OpenAI API](openai-api.md)** — `POST /v1/chat/completions` and `GET /v1/models`,
  relayed to the chat plugin, streaming included.
- **[Chat client](chat-client.md)** — package `omnichat`: what a glimmer application
  needs to chat through omni, the `Transport` an application supplies, the approval
  rule, and the `filed` meta.
- **[Saved views](saved-views.md)** — screens an AI client writes as text, stores in the
  `SavedViews` table, and garnish opens: the file form, the Bindings JSON, and what renders live.
- **[Saved tree filters](saved-tree-filters.md)** — named filters for one bound table,
  private to their author or shared with a group (and every group beneath it), in the
  `SavedTreeFilters` table; who sees and who changes them, curators (`write` on
  `sharedfilters`), each person's default pointer in `SavedTreeFilterDefaults`, and
  the `viewer` and `savedTreeFilterAccess` root fields.
- **[Saved board layouts](saved-board-layouts.md)** — each person's private arrangement
  of one kanban board's lanes, one per person and board, in the `SavedBoardLayouts`
  table: the private-row rules of saved tree filters, and the list-then-create-or-update
  write.
- **[Contributing conventions](../../../glimmer/docs/kb/contributing.md)** — glimmer's contributing guide: invariant doc comments, a `doc.go` per package and regression tests for cross-component bugs follow it.

## Optional tooling

None of this is required to work in omni. The resident `mci serve` answers `context_get`, `ticket_search`, `design_validate` and `go_test` over `POST /mcp`; it serves no search tool. `context_search` and `context_fetch` do not exist. Search is `search_find`, `search_read` and `search_symbols`, served from omni's own `/mcp` (see [MCP](mcp.md) and [Search](plugins/search/search.md)).
