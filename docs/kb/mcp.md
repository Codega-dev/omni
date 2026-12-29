# MCP: omni as a datastore for AI clients

omni serves the Model Context Protocol at `POST /mcp`, the way it serves GraphQL on
`/query` and the OpenAI shape on `/v1/chat/completions`: a transport over the engine, not a
plugin. A person who wants omni as a datastore through Claude gets five things — see the
schema, try a change, apply it to their own fragment, read rows, write rows — plus the DSL
reference. mci's MCP is a separate dev surface and is never forwarded here.

## The endpoint

JSON-RPC 2.0 over Streamable HTTP: one message per `POST`, answered with a plain JSON
body (no SSE stream; `GET` and `DELETE` answer 405). `protocolVersion` is `2025-06-18`.
Methods: `initialize`, `notifications/initialized`, `notifications/cancelled`, `ping`,
`tools/list`, `tools/call`, `resources/list`, `resources/read`; anything else is `-32601`.
Every request with an id gets exactly one response, a panic included; a notification gets
none. A body over 4 MiB is refused, never truncated: the answer is a single JSON-RPC error
with id `null` and the message `request body exceeds 4194304 bytes`, and nothing runs. An `Origin` header, when present, must match the server's own host or the request is
refused (the DNS-rebinding guard).

The route sits behind the same authenticator as `/query`, so JWT (a session's, or
an OAuth access token's) and API-key identities all work here; an OAuth access token works
*only* here, because its `aud` is `<origin>/mcp` and every other route refuses an audience it
does not accept ([OAuth for AI clients](auth-and-identity.md#oauth-for-ai-clients)); an unauthenticated request gets 401
with `WWW-Authenticate: Bearer resource_metadata="<origin>/.well-known/oauth-protected-resource"`, and behind the per-user limiter (not the query limiter, because
`schema_apply` can run for seconds). Row permissions, scoping, validation and events are the
engine's as always.

## Connect Claude Code

```
claude mcp add --transport http omni <origin>/mcp
```

Then run `/mcp` in Claude Code and choose **omni** to sign in. The client finds omni's
authorization server from the 401 challenge, registers itself, and opens a browser where you
sign in and approve it; it then holds a one-hour token it refreshes by itself. This is OAuth
2.1 with omni as the authorization server — see
[OAuth for AI clients](auth-and-identity.md#oauth-for-ai-clients). It needs the public origin
(`OAUTH_REDIRECT_BASE`) configured. Claude Desktop and claude.ai connectors take the same
URL, `<origin>/mcp`, and do the same dance.

**The developer path.** A script, or a developer who would rather paste a credential, sends an
API key in a header; no browser, no consent, and the key does not expire with a token:

```
claude mcp add --transport http omni <origin>/mcp --header "Authorization: Bearer <key>"
```

Prefer the OAuth sign-in for an AI client: its access is scoped to that client, expires, and
can be revoked on its own (`DELETE /oauth/grants/{id}`), where a key in a config file is your
whole identity until you delete it.

## Tools

`tools/list` shows these eight engine tools, then any [plugin tools](#plugin-tools) the caller may call.

| Tool | Arguments | Result |
|---|---|---|
| `schema_get` | `fragment?: string` | The merged DSL with fragment markers, or one fragment's text (what `GET /schema/dsl` serves). |
| `schema_plan` | `fragment: string`, `dsl: string` | The diff steps and the `destructive` flag. Applies nothing. |
| `schema_apply` | `fragment: string`, `dsl: string` | Applies the fragment and hot-reloads the schema. |
| `query` | `query: string`, `variables?: object` | Runs a GraphQL document as the caller. A document with a mutation is refused: "use mutate". |
| `mutate` | `query: string`, `variables?: object` | The same executor, mutations allowed. |
| `schema_guide` | `page?: string` | The reference pages: the six static pages below (default `schema-dsl`), plus `tables` (one line per live table) and `table:<Name>` (one table's fields and copy-ready examples). |
| `app_upload` | `group?: string`, `label?: string`, `files: [{path, size_bytes, mime_type?}]` | Creates a web app version and mints a presigned upload address per file. Result: `{"version_id","group_id","files":[{"path","url","method","headers","expires_at"}]}`. Never clipped. |
| `app_publish` | `version_id: string` | Confirms every uploaded file of the version and publishes it live. Result: `{"version_id","group_id","url"}`. |

Read-only tools carry the standard MCP annotation in `tools/list`: `annotations: {"readOnlyHint": true}`. It is set on `schema_get`, `schema_plan`, `query` and `schema_guide`, and on a plugin tool whose spec marks it read-only; `mutate`, `schema_apply`, `app_upload` and `app_publish` carry no hint, so a client can decide which calls need a person's approval.

`tools/list` also names each tool's owner in `_meta: {"omni/owner": "<name>"}`. omni's own tools report `omni`; a plugin tool reports the plugin's approved name, found from the authenticated identity of the connection that holds its handler — never from the name the plugin writes in its register frame. A tool whose owner cannot be found carries no `_meta` entry, and a plugin approved under the name `omni` is reported with no owner rather than as omni itself.

`schema_plan` and `schema_apply` run the same code as `POST /schema/plan` and
`/schema/apply`, and the same gate: a group's fragment is named for its handle, and a user
needs the `schema` grant at that group's path. Errors are the HTTP handlers' messages
verbatim. `allowDestructive` is not an argument: it stays operator-only on the HTTP route,
so a destructive change goes through the backup-covered path or is refused. Always
`schema_plan` before `schema_apply`.

A tool's failure is returned as `isError: true` content, never a protocol error. A result
longer than `MCP_RESULT_LIMIT` bytes (see [Configuration](configuration.md); default
262144) is cut at that length and suffixed with a line saying so and naming `limit`/`offset`
pagination.

## Plugin tools

A plugin advertises a handler as a tool with `p.Tool` / `p.ToolReadOnly` (see
[Plugins](plugins.md#tools) "Tools"); it is opt-in. The search plugin advertises
its tools and the wiki plugin its own (reading, drafts, [adding a fact](plugins/wiki/wiki.md#model-tools)), each listed under its MCP name (the handler name with `.` replaced
by `_`). A spec marked read-only lists with the read-only hint above.

- **Listing by grant.** `tools/list` appends, after the engine tools, one tool per advertised
  spec for which the caller holds `invoke` on `handler:<name>`, so a caller lists only what
  they may call. `auth.*` handlers are never listed. Each carries its plugin's approved name
  in `_meta` as `omni/owner` (see [Tools](#tools)), from the holding connection's identity
  rather than the tool's name.
- **Calling.** `tools/call` sends the arguments as the JSON body through the same relay as
  `POST /plugin/<name>`: server-only refusal, the invoke gate, identity and quota
  enrichment, the per-handler timeout. The plugin's response bytes are the text content.
- **As the caller.** A call from a person carries a delegated token for them, so a plugin
  that opts in runs its omni calls as the caller, under the caller's grants, rather than as
  itself (see [Plugins](plugins.md#acting-as-the-caller) "Acting as the caller"). A tool
  whose work outlasts the call's budget returns a job id the caller polls (see
  [Plugins](plugins.md#tools) "Long work").
- **Errors** are `isError` content: a plugin error is `{"code": …, "message": …}` so a model
  can branch on `NOT_ALLOWED`, `RATE_LIMITED`, `UNSUPPORTED`, `NOT_FOUND`; no attached plugin is
  "plugin not attached"; a timeout names the budget; a caller without the grant gets "not
  authorized to invoke <handler>" even when calling a tool it was never shown.
- **Any plugin, mci included.** Every plugin publishes tools here the same way, through
  `p.Tool` on its handler connection; mci's tools list and relay beside the others, under
  the same invoke grants.

## Resources

`resources/list` names six pages as `omni://docs/<page>` (`text/markdown`), embedded in the
binary: `schema-dsl`, `queries-and-filtering`, `mutations`, `user-tables`, `saved-views`, `ticket-recipes`. `resources/read`
returns the text. `schema_guide` returns the same text for clients without resource support, and additionally serves two
computed pages that are not resources: `tables` (one line per table in the live schema) and `table:<Name>` (that table's
fields with their GraphQL names, the directives a caller must honor, and copy-ready list/create/update/delete examples).
The `initialize` reply carries short instructions: read `omni://docs/schema-dsl` before
writing DSL, plan before apply, and name your tables `<handle>_<Table>`. It also says to give someone a screen by writing a
saved view (read `omni://docs/saved-views` first), that `table:<Name>` gives one table's fields and examples and
`ticket-recipes` covers tickets, that this server changes data, tables and views and does not write application code, that to put an
already built web app on it a client calls `app_upload`, PUTs each file to the address it returns, then calls
`app_publish`, and that generated programs sign the user in and never embed an API key or the session's token.

## Sessions and attribution

`initialize` mints an `Mcp-Session-Id` and keeps the client's name in memory for an hour of
idle time. A later request presenting the id carries that name; an absent or expired id is
not an error, the name is then empty. Audit rows written during a tool call carry
`source = mcp` and, when the client is known, `client: <name>` in `message`. For a caller
holding an OAuth token the name is the token's `client` claim — the name the person approved at
consent — which outranks the self-declared session name; the session name is the fallback for
API-key callers.

## Not here

No SSE stream, no `tools/list_changed`, no prompts and no sampling. OAuth scopes do not
exist either: the signed-in person's permissions are the scope.

## See also

- [Integrating with omni](integrating-with-omni.md) — the HTTP routes the tools sit over.
- [Schema management](schema-management.md) — plan/apply and the group-fragment gate.
- [Auth & identity](auth-and-identity.md#oauth-for-ai-clients) — the OAuth flow behind the sign-in.
- [Audit trail](audit-trail.md) — the `source` column.
