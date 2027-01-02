# Plugins

A plugin is where omni's domain smarts live. The server is deliberately dumb — it
does mechanical CRUD, permission checks, scoping, auditing, and events, and *nothing*
domain-specific. Approval workflows, a git backend, a search index, an AI call, a
wiki renderer: none of that belongs in the engine, and none of it can be expressed
as a schema. It belongs in a plugin.

This is the third home for intelligence named in the [Philosophy](philosophy.md): the
schema declares what your domain *is*, the consumer (garnish) owns the application,
and a plugin supplies behavior that can't be declared. The plugin is smart; omni just
routes to it.

This page is the reference for plugin authors — a primary audience for omni.
New here? Start at [Writing your first plugin](plugin-authoring.md), then
come back for the details.

---

## The model

A plugin is **not** a server extension and runs **no in-process hook**. It is a
separate program, anywhere, that:

- authenticates as a `Users` row of `kind = "plugin"` holding an API key, and
- talks to omni over two channels:
  - the ordinary **GraphQL API** (`/query`, `/subscriptions`) — a plugin is a
    GraphQL client like any other; and
  - a **reverse-RPC channel** — the plugin opens a WebSocket, registers named
    handlers, and the server proxies inbound `POST /plugin/<handler>` client calls
    back down that socket. This is how a client *calls into* a plugin.

The reverse-RPC direction is what makes plugins powerful: garnish can invoke
`git.write` or `search.query` over plain HTTP, and the server routes that call to
whichever plugin registered the handler — without the plugin needing a public
address, a TLS cert, or an inbound port. The plugin dials out; calls come back on the
same socket.

A plugin has no special status. It can do exactly what its user's permissions allow,
and no more. There is no backdoor — an SDK invariant.

What is **not** a plugin, by the registration test (no `Handle` / `OnEvent` /
`Publish` under a plugin identity, no plugin):

- one-shot CLIs (seeders, indexers, migrations) — they *work with* omni but
  register nothing; they are a plugin's **tooling**;
- bridges/integrations (an MCP server, a webhook forwarder) — they consume
  omni and serve some other protocol outward;
- GUI-owned clients (a designer's agent loop);
- infra processes (backup agents).

---

## The SDK

The [`plugin`](../../plugin/) package wraps all the HTTP + WebSocket plumbing behind a
small typed API: auth, transport, reconnection with backoff, the reverse-RPC handler
loop, subscriptions, and an opt-in deduper. You bring handler functions.

### A minimal reverse-RPC plugin

```go
package main

import (
    "context"
    "encoding/json"
    "log"
    "os"

    "example.com/omni/plugin"
)

func main() {
    // Pick the credential path for where this plugin runs (see "Getting an
    // API key"): endpoint from the ini ("" = the dev default), enrol token
    // from the secrets file, --endpoint / --ca-file / --state-dir from args.
    secrets := plugin.ReadSecrets(plugin.SecretsPaths("my-plugin", "")...)
    creds, err := plugin.Connect("my-plugin", plugin.ConnectConfigFrom("", secrets, os.Args[1:]))
    if err != nil {
        log.Fatal(err)
    }

    p, err := plugin.New(creds)
    if err != nil {
        log.Fatal(err)
    }

    p.Handle("my.greet", func(ctx context.Context, body []byte) ([]byte, error) {
        // The server vouches for who is calling — read it from context, not body.
        id, _ := plugin.IdentityFromContext(ctx)
        return json.Marshal(map[string]string{"hello": id.Email})
    })

    log.Fatal(p.Run(context.Background())) // blocks; reconnects on drop
}
```

A client then calls it with `POST /plugin/my.greet` (a JSON body), and the response
is the bytes the handler returned.

### SDK API at a glance

| Surface | Purpose |
|---|---|
| `plugin.Connect(name, cc)` | Credentials by the path that fits where the plugin runs: socket or loopback bootstrap, a stored enrolled key, or one-time enrolment |
| `plugin.ConnectConfigFrom(endpoint, secrets, args)` | Build the `ConnectConfig`: the ini endpoint (`--endpoint` wins), `OMNI_ENROLL_TOKEN` from the secrets map, `--ca-file` and `--state-dir` from args; never the environment |
| `plugin.ReadSecrets(paths...)` / `plugin.SecretsPaths(name, anchor)` | Read the plugin's secrets file (`/etc/omni/<name>.secrets`, else its dev copy beside the dev ini) into a map |
| `plugin.New(creds)` | Build a `Plugin` (Client + Dedup) |
| `p.Handle(name, fn)` | Register a reverse-RPC handler (`POST /plugin/<name>`) |
| `p.Tool(name, desc, schema, fn)` | `Handle` plus an advertisement the omni MCP endpoint lists as a tool (opt-in) |
| `p.ToolReadOnly(name, desc, schema, fn)` | `p.Tool` marked read-only (touches nothing) |
| `plugin.RequireFreshSignIn(ctx, maxAge)` | The caller's identity if they signed in again for this call, else a `FRESH_SIGN_IN_REQUIRED` refusal |
| `p.HandlerMode` | `ModeLoadBalance` (default) or `ModeExclusive` (sole owner) |
| `p.OnEvent(field, filter, handler)` | Subscribe to an engine subscription field |
| `p.Query / p.Mutate(ctx, q, vars, &out)` | Typed-decoded GraphQL query / mutation |
| `p.Client.HTTPClient(timeout)` | An `http.Client` for hand-built requests to omni, such as calls to another plugin, that keeps up with the plugin's key |
| `p.Publish(ctx, type, payload)` | Emit an ephemeral event (no table, no row) |
| `p.PublishTo(ctx, groupID, type, payload)` | The same on a `scoped` channel, for one group |
| `p.Client.CallerMayInvoke(ctx, handler, groupID)` | Whether the caller holds the grant to invoke `handler` for that group |
| `p.Dedup.Seen(ev)` | Idempotency guard — first line of every side-effecting event handler |
| `p.Run(ctx)` | Connect everything; block until ctx is done |
| `ask.New(p.Client)`, `ask.JSON` (`plugin/ask`) | One question to the operator's model through the chat plugin, as the caller (under `plugin.AsCaller`): their `chat_user`, their quota. Streams, so it may take longer than one call's budget; asks again when the model is busy or its JSON is none |

`p.Run` blocks until the context is cancelled, running every registered subscriber
and the reverse-RPC handler connection in their own goroutines, each reconnecting on
drop with exponential backoff (**1s → 30s** cap, from 1s again after a connection that
held). It returns early only on a
programmer error (an empty handler name, a nil handler, a missing field) — transient
network failures never bubble out, they stay inside the reconnect loop.

### Tools

A handler becomes a model-facing tool only when the plugin says so: `p.Tool` is
`Handle(name, fn)` plus a `ToolSpec{Name, Description, InputSchema, ReadOnly}` that rides
every `register_handlers` frame (replayed on reconnect). A nil schema means
`{"type":"object"}`. `gpu.*`, `review.*`, config handlers and other page RPCs stay plain
`Handle`: a long `tools/list` costs the model context on every session.

- **Naming.** The MCP tool name is the handler name with every `.` replaced by `_`
  (`search.query` → `search_query`); the Claude API refuses dots.
- **What the server refuses.** A frame whose tool names are not a subset of its handlers,
  whose descriptions are empty, or whose MCP name collides with another handler's or with an
  engine tool (`schema_get`, `query`, …) is refused naming the tool and the cause. The
  refusal is not fatal: the server registers the plugin **dark** (no handlers, no tools, the
  full announcement still recorded, the connection kept open) and acks `registered` with
  `attached: false` and `reason: "tool <name>: …"`; the SDK logs it like `pending`. Every
  other register error still arrives as an `error` frame. A dark (pending or disabled)
  plugin never routes, so it never lists, and a detached plugin's tools vanish with its
  handlers. When load-balanced instances advertise
  different specs, the most recent registration wins.
- **What the model sees.** On `POST /mcp`, `tools/list` shows the spec to a caller granted
  `invoke handler:<name>`; `tools/call` relays through the same path as `/plugin/<name>`
  (see [MCP](mcp.md) "Plugin tools"). `auth.*` handlers are never listed or callable.

**Long work.** A relayed call has the handler's budget (30 seconds by default,
`DispatchTimeout`, or its `Timeouts` entry), and MCP clients bound a call on their own as
well. A tool whose work can run longer does not hold the call open: it starts the work,
waits for part of the budget, and returns either the result or a job id the caller polls
with a status tool. Work that writes to omni as the caller near its end still can: the
delegated token lives an hour (see "Acting as the caller").

### Typed errors

Errors come back typed; branch on them with `errors.As`:

- `*plugin.TransportError` — network failure, HTTP non-2xx, malformed envelope.
  Often retryable. **A rate-limit 429 surfaces here** — back off and retry.
- `*plugin.GraphQLError` / `plugin.GraphQLErrors` — server-side errors from the
  GraphQL `errors` array: validation failures, permission denials.
- `*plugin.SubscriptionError` — a subscription protocol problem (server sent
  `complete`/`error`, bad `connection_ack`). The subscriber reconnects on its own.

### Refusal codes

A handler returns `plugin.Refusef(code, format, …)` when its caller must tell a
deliberate answer from a fault. Over `POST /plugin/<handler>` it arrives as
`{"code", "message"}`; any other handler error has the code `HANDLER_ERROR`.

| Code | Meaning |
|---|---|
| `NOT_ALLOWED` | The answer is no; do not retry elsewhere |
| `RATE_LIMITED` | A refusal that lifts with time |
| `UNSUPPORTED` | This handler does not serve this request's subject |
| `NOT_FOUND` | What the request names does not exist |
| `FRESH_SIGN_IN_REQUIRED` | Sign in again and repeat the call |

Three more codes come from the connection, not from a handler:

| Code | Meaning |
|---|---|
| `REQUEST_TOO_LARGE` | The request is over 8 MiB; the handler never saw it |
| `REPLY_TOO_LARGE` | The handler ran, but its answer is over 16 MiB |
| `PLUGIN_DISCONNECTED` | The plugin went away before it answered; the handler may have run |

---

## Getting an API key

Plugins authenticate with an API key resolved against the same `ApiKeys` table as any
other client. There are three ways to get one — pick the one that matches where the
plugin runs. Every official plugin main calls `plugin.Connect(name)`, which picks
the right path on its own.

**1. Same-host bootstrap (socket).** The path for a plugin running on the same
host as the server. `plugin.Connect(name)` finds the peer-checked socket and
`POST`s to the server's `/plugin/bootstrap` endpoint. The server mints an
**ephemeral** key for that name, held in memory for the server's lifetime, and
returns it. No secret to provision, store, or rotate — the key vanishes on
restart and the plugin re-bootstraps automatically on its next startup.

**In production the bootstrap is peer-checked.** Under `omni.service` the server
serves bootstrap on a Unix socket, `/run/omni/bootstrap.sock`
(`cmd/omni/bootstrapsock.go`). The kernel tells the server which OS user is calling,
and a key for `<x>-plugin` goes only to system user `omni-<x>`, the account the
plugin's unit runs as. `plugin.Connect` uses the socket whenever it exists, so
plugins change nothing and still store no key. A plugin packaged outside this repo
must follow the same naming: connect as `<x>-plugin`, run as `omni-<x>`.

**Bootstrap keys live for one omni boot.** A restarted omni forgets every key it
minted, so a still-running plugin's next HTTP call fails with 401 and its next
registration or subscription is refused as a credential failure. The SDK answers
that — and only that — by re-calling the bootstrap for the same name (at most
once per 10 seconds per client, shared across every connection of that client)
and retrying once with the fresh key. An enrolled key
never refreshes this way (its renewal arrives on the registration socket): a
rejected stored key is an operator problem and keeps failing loudly instead of
being papered over.

**Registration binds the name to the identity.** A plugin's first registration
records its service account on its `plugins` row; the operator approves that name
and identity together, and a later registration under the name by any other
identity is refused before the row is touched. Under the default
`PLUGIN_TRUST = packaged` policy a plugin the box installed — a roster drop-in
or the baseline seed (in dev, a discovered checkout) — is trusted at install:
its row is created approved and marked `Plugins.packaged`, because the install
is the trust decision. That holds for official plugins shipped from their own
repo too: `mci` is large and optional, so it lives in `../mci`, but its package
installs a drop-in like any omni plugin and `omni dev` discovers its sibling
checkout (`OMNI_DEV_SIBLING_PLUGINS`). A plugin that only announced itself over
the network (a remote third-party plugin, a hand-run bridge) always lands
pending under either policy. `PLUGIN_TRUST = manual` leaves every row pending
for deployments that approve each plugin by hand. A plugin whose identity
legitimately changed is recovered with `POST /plugins/approve {"id": ..., "rebind":
true}`, which clears the binding and returns the row to pending.

**2. Remote enrolment (token → key → rotation).** The path for a plugin on
another host, which cannot reach the socket. Humans stop handling keys: the
server issues the key, expires it, and renews it.

1. On the box, an operator mints a one-time token: `omni enroll-token --name
   <x>`. The server stores the token's hash (never the token) with a 24h
   expiry on the plugin's row — upserted pending when absent — audits the
   mint, and prints the token once.
2. On the remote host, the plugin starts with `OMNI_ENROLL_TOKEN` in its
   secrets file (and its ini's `OMNI_ENDPOINT`, or `--endpoint`, pointing at
   the server's HTTPS listener).
   `plugin.Connect(name)` redeems the token over `POST /plugin/enroll`, which
   consumes it (a second redemption is a 403), ensures the service account
   under the existing `<name>@localhost` convention so a plugin moving
   between hosts keeps its identity, and returns a random key with
   `expires_at` about 90 days out. The key is persisted to
   `<state dir>/omni-credentials.json` (0600; the state directory is
   `--state-dir`, else `platform.StateDirectory()`, systemd's
   `STATE_DIRECTORY`), so the next start reads the file and
   makes no request. The identity stays pending until approved, so the key
   can do nothing until then.
3. The key is renewed without operator action. When the session's key
   expires within 7 days — checked at registration and once a day on the
   heartbeat — the server mints a replacement, sends it down the
   registration socket as a `credentials` frame, and moves the old key's
   expiry ten minutes out so in-flight calls still work. The SDK swaps the
   key through the `Client` and rewrites the file. An operator can also
   rotate on demand with `POST /plugins/rotate {"id": ...}`, which delivers
   the same frame to the live session.

   Trust the appliance's CA with `--ca-file`: a PEM bundle added to the
   plugin's HTTP and WebSocket trust roots. Absent, the system roots apply.

**3. Dev loopback.** On a developer machine there is no socket, no stored
file, and no token, so `plugin.Connect(name)` falls back to the
loopback-only `/plugin/bootstrap` HTTP route (`127.0.0.1`/`::1` only,
unauthenticated, `pluginRegistry.bootstrapHandler`). It hands any local
process any plugin's key, which is acceptable on a developer machine and
not on an appliance, and the server logs a warning when it falls back to
it.

However the key is obtained, it is a secret: never log it.

---

## The request envelope (identity + groups + quotas)

When a client calls `POST /plugin/<handler>`, the server builds a **request
envelope** and forwards it to the plugin alongside the body. The envelope carries
four things the server **vouches for**:

```go
type Identity struct {
    UserID   string   // verified principal
    Email    string   // enriched from the DB
    GroupIDs []string // the caller's group memberships
    BillingGroupID string // the group whose quota gates this caller ("" = none)
    Kind     string   // "human" | "plugin" | "service" (Users.kind; see Auth & identity "Service accounts")
    AuthTime   int64  // when the caller signed in again for this call, Unix seconds; 0 = they did not
    AuthMethod string // how: "oidc" | "email"; "" = they did not
}

CallerToken string // a delegated token for Identity, minted for this one request;
                   // empty when the caller cannot be delegated (see "Acting as the caller")

type Quota struct {                  // see Quotas & rate limits
    MaxStorageBytes, StorageBytesUsed int64   // <0 = unlimited, 0 = deny-all
    MaxAISpendCents, AISpendCentsMonth int64
}
// ... plus a second Quota: the billing GROUP quota (same shape, same rules)
```

The server derives the identity **only from the authenticated session** — never from
the request body — and *overwrites* anything the client put there
(`internal/engine/plugin_http.go`, `identityFor`). `EnrichIdentity` fills in the
email, group memberships, and billing group from the DB; `EnrichQuota` resolves the
user quota **and** the group quota (both wired in `cmd/omni/main.go`).

On the plugin side the SDK lifts the envelope onto the handler's context, so handlers
read it through context helpers:

```go
p.Handle("git.write", func(ctx context.Context, body []byte) ([]byte, error) {
    id, _ := plugin.IdentityFromContext(ctx) // who the server says is calling
    uq, _  := plugin.QuotaFromContext(ctx)      // their plan limits + usage
    gq, _  := plugin.GroupQuotaFromContext(ctx) // their billing group's
    // allowed only while NEITHER axis is over: deny if userOver || groupOver
    // commit authored as id.Email, gated by uq + gq...
})
```

**The discipline that matters:** a plugin reads identity and quotas **only from the
context**, never from the client-supplied body. The shape mirrors a JWT claim set
(subject, email, groups) on purpose — a future JWT auth path is a drop-in. This is a
typed invariant on `pluginproto.Identity`: trust the envelope, re-check nothing, and
never trust the body. The git example does exactly this — it derives the commit
author from `IdentityFromContext`, not from a field the client sent.

### Requiring a fresh sign-in

A handler that records something in a person's name can require that they signed in again for this
very call:

```go
p.Handle("docs.approve", func(ctx context.Context, body []byte) ([]byte, error) {
    id, err := plugin.RequireFreshSignIn(ctx, 5*time.Minute)
    if err != nil {
        return nil, err // FRESH_SIGN_IN_REQUIRED
    }
    // id.UserID signed in at time.Unix(id.AuthTime, 0), by id.AuthMethod.
})
```

- **What the client does.** On `FRESH_SIGN_IN_REQUIRED` it runs the fresh sign-in and repeats the
  call with the signing proof in the `X-Omni-Signing-Proof` header ([Auth & identity](auth-and-identity.md)
  "Fresh sign-in: the signing proof").
- **What the plugin sees.** Only `AuthTime` and `AuthMethod`. The server checks the proof and uses it
  up before the handler runs, and never relays it. A proof buys one call, so a handler that signs
  several things takes them in one request. If that call fails, the person signs in again.
- **Where it works.** `POST /plugin/<handler>` from a person's own client. A call over MCP, from
  another plugin (`AsCaller` included) or from the server never carries a fresh sign-in.
- **Older servers** leave the fields empty, so the handler refuses.
- **Tests.** `plugin.WithIdentity` fabricates the fields for a handler under test.

### Acting as the caller

A plugin's own key is a `kind = plugin` principal: it sees every group and holds the
plugin's grants. A handler that writes to omni with it lends whoever invoked the handler the
plugin's access. So for each relayed call from a person, omni puts a short-lived delegated
token for that person in the envelope (`CallerToken`; see [Auth & identity](auth-and-identity.md)
"Delegated tokens"), and a handler opts in to calling omni as its caller:

```go
p.Tool("notes.add", "Add a note for the caller.", schema, func(ctx context.Context, body []byte) ([]byte, error) {
    ctx, err := plugin.AsCaller(ctx)
    if errors.Is(err, plugin.ErrNoCaller) {
        return nil, plugin.Refusef(plugin.CodeNotAllowed, "notes.add acts only for a person")
    }
    // p.Mutate / p.Query / p.Client.Execute now authenticate as the caller:
    // their @personal and @scoped rows, their grants, their trail entry.
    return nil, p.Mutate(ctx, addNote, vars, nil)
})
```

- **Opt-in, never default.** A handler that never calls `plugin.AsCaller` calls omni with the
  plugin's key exactly as before. A plugin's own key is for its own background work: event
  handlers, schedules, housekeeping. `plugin.AsSelf(ctx)` switches back inside a relayed
  request.
- **No token** (`ErrNoCaller`): the caller is a plugin or the operator token, the dispatch
  came from the server, or the server predates delegation. Refuse with `NOT_ALLOWED` rather
  than fall back to the plugin's key.
- **Where it works.** `/query`, `/files/` and `/plugin/<name>` (calling another plugin as the
  caller). Every other route refuses it. A 401 under `AsCaller` is returned, never answered
  by refreshing the plugin's key: the caller's grants changed or the hour ran out.
- **Hand-built requests.** Send them with `p.Client.HTTPClient(timeout)` (see
  [Calling another plugin](#calling-another-plugin)), which carries the caller token under
  `AsCaller` and the plugin's key otherwise. `p.Client.Bearer(ctx)` returns that token for a
  request sent some other way.
- **Work done later.** A caller token is gone when its request is. A plugin that does
  something later for the person who ordered it (publish at nine tomorrow) asks again at that
  time, with its own key: `canPerform(resource: "handler:<name>", action: "invoke", user: $id)`.
  Only the plugin that serves the handler may name another user; everyone else is refused,
  whatever the answer. A disabled or deleted account may do nothing, and a grant taken away
  counts at once.
- **Tests.** `plugin.WithCallerToken(ctx, token)` fabricates the envelope's token for a
  handler under test, as `plugin.WithIdentity` does for the identity.

### One plugin, several groups

omni lets a call through to a handler when the caller holds its `invoke` grant in any group. For
a plugin with one subject that is the whole question. A plugin that keeps something of its own
for each of several groups (a repository, a mailbox) has to ask one more: may this person do
this *here*?

```go
if ok, err := p.Client.CallerMayInvoke(ctx, "docs.read", repo.GroupID); err != nil {
    return nil, err
} else if !ok {
    return nil, plugin.Refusef(plugin.CodeNotFound, "there is no repository %q", name)
}
```

- The operator enables the module for each of the groups, and the templates of `roles.txt` do the
  rest: a role held in a group above reaches all of them, one held in a neighbour none.
- The question goes to omni's permission engine as the caller, so the plugin decides nothing
  itself. Ask it in one place that every handler passes, before the request's subject is touched.
- Answer a refusal as you answer a name that does not exist, or the refusal tells that it does.
- Events go out with `p.PublishTo` on a channel declared `access scoped`.

The wiki plugin's repositories are the worked example ([wiki](plugins/wiki/wiki.md)).

### Calling another plugin

Plugins have no address for one another: a call is a `POST /plugin/<handler>` to omni, which
checks the caller's `invoke` grant and vouches for who it is.

```go
omni := p.Client.HTTPClient(35 * time.Second)
req, err := http.NewRequestWithContext(plugin.AsSelf(ctx), http.MethodPost, base+"/plugin/git.ls", bytes.NewReader(body))
// ...
resp, err := omni.Do(req)
```

- **Never keep the key.** omni forgets the keys it handed out when it restarts, and rotates
  enrolled ones, so a copy made at startup stops working. `HTTPClient` sends the key the client
  has at that moment; set no `Authorization` header (`TestPluginsNeverHoldTheirKey`).
- **After a 401** it gets a fresh key once and sends the request once more, as `Execute` does.
  A 401 comes from the server's authenticator before any handler runs, so nothing happens
  twice; no other answer, and no network failure, is retried. Of many calls refused together
  one refreshes. A body that is not a `bytes.Reader`, `bytes.Buffer` or `strings.Reader`
  needs `GetBody`, or the 401 is the answer.
- **Whose call it is.** The context decides: under `AsCaller` the person's token goes out, is
  never retried and never replaced by the plugin's key. A request that brings its own
  `Authorization` header is sent as it is. Use `plugin.AsSelf(ctx)` for a call that must be the
  plugin's whatever the context.
- **Only omni gets a token.** A request to any other host, a redirect's included, carries none.

---

## Reverse-RPC handlers and registration modes

`p.Handle(name, fn)` registers a handler. The plugin announces its handler names to
the server in a `register_handlers` frame on its WebSocket; the server then routes
matching `/plugin/<name>` HTTP calls down that socket and waits for the response.
Handlers run in their own goroutine, so a slow one doesn't block the receive loop.

Two registration modes (`p.HandlerMode`):

- **`ModeLoadBalance`** (the default) — multiple plugin instances may register the
  same handler; the server spreads calls across them. Use it for stateless handlers.
- **`ModeExclusive`** — this plugin is the *sole* owner of its handlers; a second
  plugin registering the same name is rejected. Use it for **stateful** plugins —
  the git plugin owns a repo, the search plugin owns its collections, so both set
  `ModeExclusive`.

HTTP status mapping the caller sees: no plugin registered → **503**; handler timed
out → **504**; the request is too large → **413**; the plugin returned an error, its
answer is too large, or it disconnected → **502**; a signing proof was refused → **403**
(**503** when it could not be checked); other → **500**.

**Message size.** Every call to a plugin shares its one socket. A request may be 8 MiB and
an answer 16 MiB, counted as sent: with the envelope, and with `<`, `>` and `&` escaped to
six bytes each. A larger one is refused at once with a code from
[Refusal codes](#refusal-codes), and other calls on the socket are not affected. A handler
whose answer can grow past that returns it in parts, or as a file.

### Approval before work

A named registration lands **pending**: the server records the announcement
(handlers, proposed schema) on the plugin's `Plugins` row, but
routes nothing to it — no reverse-RPC delivery, no event subscriptions, and
the plugin's own API key resolves to "not approved" over HTTP — until an
administrator flips the verdict with `POST /plugins/approve`. A subscribe
from a dark plugin principal is refused with a message naming the switch:
`plugin is not approved; subscriptions are refused until an administrator approves it`
for a pending or rejected verdict, and
`plugin is disabled; subscriptions are refused until an administrator enables it`
for an approved row whose enabled switch is off. The verdict wins when both
apply: approve first, enable on the next attempt. A **rejected**
plugin's register frames are refused with a message naming the verdict
(surfaced by the SDK terminally, like a shutdown — no reconnect loop), and
re-attempts bump a quiet counter the admin audits from the plugins page.
Approval is per plugin identity, so code iterations never re-prompt; version
changes are logged, not re-gated. `Run` returns early (terminally) on
`ErrReplaced` (same identity took over), `ErrRegistrationRejected`
(conflicting exclusive claim, or a rejected verdict), and `ErrShutdown`
(operator kill) — everything else reconnects with backoff.

---

## Subscriptions from plugins

A plugin can also *react* to engine events instead of (or as well as) serving calls.
`p.OnEvent(field, filter, handler)` subscribes to one of the engine's subscription
fields over `graphql-transport-ws`:

```go
// Every ticket event the plugin can see:
p.OnEvent("ticketsEvents", nil, handler)

// Only updates in one group:
p.OnEvent("ticketsEvents", map[string]any{
    "eventType": "tickets.updated",
    "groupId":   "abc-123",
}, handler)
```

`field` is the camelCase subscription field (e.g. `"ticketsEvents"`); `filter`
mirrors the engine's `<Table>EventFilter` shape — camelCase column names → scalars; a
nil filter subscribes to everything on that field. The subscriber reconnects
automatically on drop with the same 1s→30s backoff; the handler never sees the
reconnect.

An event is delivered once, to who is listening. `p.OnReconnect(fn)` runs after every
re-subscribe, to catch up on what was missed; `p.OnSubscribe(fn)` runs after the first
one too, for a plugin that keeps a copy of what its events tell of and read it before it
listened.

A plugin can also **emit** ephemeral events with `p.Publish(ctx, type, payload)` — a
signal with no table and no row, delivered to subscribers of
`events(types: [...])`. It is the symmetric inverse of `OnEvent`: relay a signal
without inventing a table to write to.

---

## Permissions

A plugin is an ordinary principal in the same default-deny RBAC/ABAC system as
a human user — one role per plugin, never a per-user grant:

- At first registration the server ensures a `GroupRoles` row
  (`system`, `plugin:<name>`) and a `Memberships` row binding the plugin's
  `Users` row to it. A root grant reaches every tree, so the plugin can serve
  every tenant without a group of its own.
- Everything the plugin needs beyond its own fragment tables is a **declared
  manifest**: a plain `permissions.txt` in the plugin's source, one grant per line,
  `<action> <resource>` (for example `read tickets`,
  `invoke handler:accounting.close_period`; `#` comments allowed). It is
  built into the program, because a package installs nothing else, and announced
  (`AnnounceManifest`, see [Plugin authoring](plugin-authoring.md)) in the
  register frame; the server stores it as `declared_permissions` on the
  `Plugins` row. Nothing is granted automatically: when declared is not a
   subset of what `plugin:<name>` holds, the plugin's status becomes
   `needs-permissions` — a server finding, like `needs-schema`, overriding the
   plugin's own claim. The finding is re-evaluated at registration and on the
   fragment apply (see [Plugin-owned schema](plugin-schema.md)). It is a finding
   only: the plugin stays connected, its handlers are served, and it keeps the
   grants it holds. What it lacks a grant for is refused, as before.
- An operator materialises the manifest by approving the **AccessRequests**
  ticket the server files for the plugin: whenever a declared grant is
  missing, the server files (or updates) one open request in the `system`
  group for the plugin's account (`grants` = declared minus granted,
  `origin = plugin`, deduplicated on content; an open
  request keeps the permissions already decided on it). This holds also while the row
  reads `needs-schema` (a grant on a core table does not wait on the plugin's
  own fragment); then `status_message` is left to the plugin's own message,
  and once the status is `needs-permissions` the row's `status_message`
  carries the ticket id for the plugins page to link. Approving it as `extend_role` onto `plugin:<name>` writes the
  missing `RolePermissions` rows, bumps the plugin user's
  `permission_version`, and records an audit event. Approving twice is
  idempotent.
- Permissions are also decided some at a time: `POST /plugins/permissions/decide`
  `{"plugin", "decision": "approve" | "deny", "grants": [{"resource", "action"}],
  "reason"?}`, behind the same gate as the request routes (a signed-in person,
  never a plugin key). Approve writes an allow rule on `plugin:<name>`, deny a
  **deny rule**, and each reverses the other. The deny rule is the memory of the
  answer: the permission counts as decided, so it is not asked for at the next
  connect, does not hold the row at `needs-permissions`, and is refused by the
  engine whatever else the plugin holds. Only declared permissions can be
  decided. The open request closes when none of what it asks for waits:
  `approved` if the plugin holds any of it, else `denied`. Denying the whole
  request denies each permission still waiting; approving it leaves earlier
  denials alone.
- The plugin's request and a human's request share one
  mechanism and one UI (see [Tickets](tickets.md)).
- Handler invocation is a resource: `POST /plugin/<handler>` authorizes
  `(caller, handler:<name>, invoke)` through the engine for every caller.
  A plugin that calls another plugin's handler declares
  `invoke handler:<name>` in its manifest. At registration the server grants
  `system_admin` invoke on each announced handler, so the operator keeps
  working. `auth.*` names stay server-only regardless of grants.
- **`@scoped` tables are implicitly filtered by the plugin user's group
  memberships** — a plugin sees no rows and no events for groups it isn't a
  member of. Plan a plugin's group memberships as part of its registration; without them, a
  scoped query returns nothing.

Grant a plugin the **narrowest** manifest that lets it do its job. Because a plugin goes
through the same GraphQL surface as everyone else, scoping, permissions, and auditing
all apply to it automatically — there is no privileged path to forget to check. See
[Permissions & scoping](permissions-and-scoping.md).

### Role templates (`roles.txt`)

A plugin that ships pages needs each tenant to decide which of *its own*
people may use the module. That is a role question inside the tenant's
group, not a group question — so the plugin ships a second manifest,
`roles.txt`, beside `permissions.txt`: one `[name]` section per tenant
role, each followed by its grants (`read invoices`,
`invoke accounting.list`; `#` comments allowed). It is built in and
announced with it in the register frame; the server stores it as `declared_roles` on the `Plugins`
row.

Templates are never instantiated at root. An operator **enables the module
for a group** — `POST /plugins/enable {"id": ..., "group_id": ...}`,
gated by the ordinary write scope (a grant reaching the group) — which
instantiates every template as a `GroupRoles` row in that group (name as
given, `template` set to `<plugin>/<name>`) with its `RolePermissions`.
Re-enabling syncs the rows to the current template (adds and removes
rules; never touches memberships). `invoke handler.*` in a template
expands to the plugin's announced handlers at instantiation and on
re-sync, all but the plugin's configuration (`<name>.config.describe` and
`<name>.config.set`) and its log (`<name>.logs.read`): those are shared by every
group the plugin serves, so only a template that names the handlers grants them. Membership in those roles is then ordinary `Memberships` rows.

---

## Idempotency / dedup

The engine does **not** sequence-number events. After a reconnect (or a plugin
restart) it may redeliver events the plugin already processed. For any event handler
with side effects — sending email, charging a card, triggering a build — guard with
the deduper as the first line:

```go
p.OnEvent("ticketsEvents", nil, func(ctx context.Context, ev eventbus.Event) error {
    if p.Dedup.Seen(ev) {
        return nil // already processed; skip
    }
    // ... real work ...
    return nil
})
```

`Dedup.Seen` is monotonic per `(ResourceType, ResourceID)`: once an event at time T
is marked seen, every later call for the same resource with `OccurredAt <= T` returns
true.

Deduper state is **in-memory and per-process**. A restart loses it — events that
arrived during downtime get re-handled on startup. Two durable upgrades exist:

* **Marks** (`plugin/marks`): claim-then-run bookkeeping with a
  self-migrating table, leases, bounded attempts, and cross-instance
  serialization on a unique key. A `deferred` claim waits for its next-run
  time without spending an attempt: `Claim` refuses it until due and
  adopts it afterwards with the same attempt count. A handler that cannot
  start returns `plugin.Defer(until, reason)` to defer this way — attempts
  unchanged, the ticket unmoved, no TicketLog row — and runs again at the
  first sweep or event at or after `until`. The same call position as `Seen`, durable
  across restarts. The mark key doubles as the idempotency key to hand to
  external systems.
* **Bound states** (`plugin.OnBoundState`): the full loop for
  state–function bindings — filtered subscription, refetch-and-compare,
  durable claims, outcome-constrained moves with TicketLog rows, and a
  reconciliation sweep (downtime catch-up + stuck detection) feeding the
  same entry point as events. A move is guarded by refetch-and-compare
  (the ticket must still be in the bound state when the move is written)
  and by a post-move check (the ticket must have left), not by a mutation
  key. A state can be entered any number of times, and each entry moves
  on its own outcome; a move that does not take spends an attempt and
  parks the ticket after `MaxAttempts` instead of re-running the work
  forever — or moves it to `BoundConfig.OnFailure`, when set, through an
  existing transition with one error TicketLog row before paging. The runner does not decide who may cross an edge: it only
  finds the outcome edge's name for its own TicketLog row. The server
  decides the move, and `MoveTo` returns a refusal as its error. See
  [Tickets](tickets.md) (state bindings).
* **Mutation keys**: stamp `X-Idempotency-Key` on a retried mutation
  (`plugin.WithIdempotencyKey`) and the server returns the original result
  instead of re-applying — scoped per principal, 24h window, creates and
  updates (deletes are naturally idempotent). The ledger table is
  engine-written only; never grant it.

At-least-once, always — never exactly-once. Keys and claims bound
redelivery; only the effector (or the external system's own key support)
can dedup a side effect that already escaped.

### Ticket moves are the server's

A plugin moves a ticket with the ordinary update mutation, and the server
validates the move exactly as it does for a person: the `transition`
permission first, then the workflow's move rules (same workflow, an edge
exists, the edge's `roles` admit the caller, its guard passes, no trap
state) — see [Mutations](mutations.md#moving-a-ticket). The server
evaluates guards and decides moves; nothing a plugin checks locally can
widen what the server allows. The `workflow` package is the shared
vocabulary and evaluator (guard grammar, roles helpers, link kinds) that
the server, mci and garnish all use, not the enforcement point: a plugin
may use it to *predict* an answer, for example to hide a button, but the
server's answer is the one that counts.

---

## Operational notes

- **Long-running handlers block the next event** (in a subscriber). A few seconds is
  fine; minutes is not. Dispatch real work to a goroutine or queue and return
  promptly. The SDK's HTTP client caps a single GraphQL call at **30s**.
  Bound-state handlers are the exception: a bound handler no longer blocks
  the event connection. The bound runner works `Concurrency` tickets on its
  own worker pool, so an event returns while its handler is still running
  and a handler may run for minutes or hours under renewal and the
  completion deadline — the sentence above no longer applies to them.
- **Rate limiting** is per-user (and per billing group) and **cost-based** (actual query time, not request
  count). A busy plugin is throttled like any other principal; a rejected call is an
  HTTP 429 (a `*plugin.TransportError`) — back off and retry. See
  [Quotas & rate limits](quotas-and-rate-limits.md).
- **Auditing** — mutations a plugin makes on `@audit` tables land in the audit log
  with the plugin user as the actor, the same as a human's.
- **Reconnection** is automatic for both subscribers and the handler connection;
  registrations are replayed on every re-dial. Bootstrap retries too: a
  starting plugin retries transient bootstrap refusals with capped
  exponential backoff until the server answers.

---

## What a plugin must not do

- **Do not connect to the database directly.** Go through GraphQL, so permissions,
  scoping, auditing, and events all apply. (A plugin may own its *own* private
  store — the search plugin does — but it never reaches into omni's database.)
- **Do not read identity or quota from the request body.** Read them from the
  context the SDK populates from the server-vouched envelope. The body is
  client-controlled and untrusted.
- **Do not assume in-process server state.** Plugins are external; the server is
  stateless toward them.
- **Do not skip `Dedup.Seen` in side-effecting event handlers.** The engine cannot
  prevent double-delivery on reconnect.
- **Do not invent env vars for operator-tunable settings.** Declare them
  with `DeclareConfig` so they are validated, editable from the garnish
  plugins page, and persisted to the plugin's ini file. Env vars carry
  secrets and deployment binding only. See
  [Configuration](configuration.md) — a tunable that exists only as an env
  var is a review failure.
- **Do not log the API key.** Treat it as a secret.

## The distribution unit

A plugin ships six things:

1. **The binary** — its own Go module (`example.com/omni-plugin-<name>`,
   `replace example.com/omni => ../..`), built against omni's **public SDK
   only** (`example.com/omni/plugin`). Never `example.com/omni/internal/*`:
   if the SDK is missing something a plugin genuinely needs, the fix is a
   minimal public surface in the SDK, not an internal import. Own-module
   keeps plugin dependencies out of the server's `go.mod` and keeps
   official plugins honest: they compile against the same SDK an external
   author gets.
2. **Its vocabulary** — any `.dsl` fragment its tables need, set on
   `plugin.Plugin.Schema` and announced in the registration frame. The
   server records it as a **proposal** on the plugin's `Plugins` row and
   never applies it: an operator approves with `POST /schema/apply`, the
   same admin gate every core schema change goes through. Until the
   applied fragment matches what the plugin proposes, the server reports
   the plugin `needs-schema` — the server's finding, not the plugin's
   claim. The finding is re-evaluated at registration and on the fragment
   apply (see [Plugin-owned schema](plugin-schema.md)). A fragment is never valid alone (a `ticket` kind extends the
   core anchor), and migration stays the server's job — a plugin ships
   vocabulary, not DDL. See [Plugin-owned schema](plugin-schema.md);
   the mci fragment is the worked example. A plugin also ships an
   idempotent **converge**, run at startup through the public API for its
   seed rows (templates, workflow states, defaults), matched by natural
   keys and safe to re-run; the server never executes plugin seeds.
   Plugins that share a vocabulary space must own disjoint row sets so
   concurrent startup cannot race.
3. **Its identity** — a `users` row of kind `plugin`, backing the API key
   it authenticates with. A plugin on the server's host needs no
   pre-issued secret: it calls the loopback-only `/plugin/bootstrap` at
   startup (`plugin.Connect`) and the server issues an ephemeral
   key, lazily creating the service-account row behind it
   (`ensureBootstrapPluginUser`). Nothing about the plugin is compiled
   into the server. Everything the plugin writes is attributed to that
   identity, never to a human.
4. **Its packaging** — a systemd unit + spec (see `packaging/` at the repo
   root) so the
   appliance deploys it as one more service under `omni.target`, plus a
   **roster drop-in**: one `{name, package, unit}` JSON file installed to
   `/usr/share/omni/plugins.d/<name>.json` (see `packaging/plugins.d/` at
   the repo root).
    The server upserts it into the plugin's `plugins` row on boot, so
    installing the package is what puts the plugin on the roster.
    Under the default `PLUGIN_TRUST = packaged` policy installing the
    package is also what approves it: the row is created approved, and a
    row an earlier registration left pending is promoted when its drop-in
    lands — the install, made by root from a checked package, is the trust
    decision. `PLUGIN_TRUST = manual` leaves every row pending for an
    administrator instead, for deployments that approve each plugin by hand.
     `package` and `unit` are the package's to change on upgrade; `enabled`,
     `desired_version`, and a `rejected` verdict belong to the operator and
    a drop-in never overwrites them.
5. **Its manifest** — a plain `permissions.txt` in the plugin's source, one grant
    per line, `<action> <resource>` (`#` comments allowed), built into the
    program and announced (`AnnounceManifest`) in the registration frame;
    the server records it as `declared_permissions` and reports
    `needs-permissions` until an operator approves the server-filed
    AccessRequests ticket — plus a `roles.txt` beside it when the plugin
    ships tenant-facing pages (see "Role templates" above). Data files, not
    Go, so the mci checker can rewrite them.
6. **Its dev manifest (optional)** — a `plugin.json` beside the plugin
    declaring how `omni dev` builds and runs it:

    ```json
    {"name": "search",
     "dev": {"build": ["sh", "-c", "CGO_ENABLED=1 go build -o $OMNI_DEV_OUT ."],
             "watch": ["*.go", "internal", "go.mod", "go.sum"]}}
    ```

    `dev.build` runs in the plugin directory with `OMNI_DEV_OUT` set to
    the supervisor's temp binary path; `dev.run` is the program to start,
    relative to the plugin directory, defaulting to `$OMNI_DEV_OUT`;
    `dev.watch` lists paths (relative) whose modification triggers a
    rebuild, defaulting to the whole directory. A Go plugin needs none
    of this: with a `go.mod` and no `plugin.json` the supervisor builds
    `go build -o $OMNI_DEV_OUT .`, runs the output, and watches
    `**/*.go`, `go.mod`, `go.sum`, `permissions.txt`, `roles.txt`.

Official vs external is *where the repo is hosted*, never *how the plugin
is built*: official plugins live in this repo under `plugins/<name>/` with
the identical shape an external repo uses.

## Design rules

- **Handler names are `<name>.<verb>`.** A handler is announced under
  its plugin's short id (`git.write`, `chat.models`), and everything
  that reasons about handlers assumes that prefix: `roles.txt`
  wildcards (`invoke git.*`) expand against announced names, and the
  `<name>.views.describe` convention finds the view handler by name.
  Nothing in the server enforces the prefix, except that it refuses `omni.`,
  [its own](plugins/views.md#the-servers-own-pages) — a misnamed handler
  registers and serves fine, then silently misses its role grants —
  so `mci plugin check` verifies it instead.
- **The server stays dumb.** A plugin owns its domain's semantics; the
  server stores rows, enforces permissions/validation/scoping by shape,
  and routes. If a rule needs a table's *name* to fire, it belongs in a
  plugin, not the engine.
- **Migration is the server's job.** A plugin declares its vocabulary;
  omni owns getting a database to that shape — the plan/apply pipeline,
  the self-migrate on boot, and the one-shot backfills that reshape
  existing rows. A plugin ships no migration code: a project that writes
  no code still needs its rows moved when a shape changes. A
  kind-specific migration living in omni is migration tooling doing the
  one thing it exists to do, not the engine deciding what a kind means.
- **Plugins are post-commit.** Handlers and subscriptions run outside the
  write transaction. A plugin that must gate writes exposes the write
  path itself (a reverse-RPC handler that validates then mutates) and
  direct writes to the guarded table are denied by role permissions —
  plugin-as-gatekeeper. There is deliberately no in-process hook surface
  for plugins.
- **Handler modes are per connection.** `ModeExclusive` for single-writer
  semantics; `ModeLoadBalance` to scale across replicas. A process
  needing both for different handlers is two plugins.
- **Exclusive takeover is identity-gated.** A new registration from the
  SAME plugin identity replaces the incumbent (restart, update, moving
  hosts) — the displaced session is closed outright and the SDK treats
  "replaced" as terminal (`ErrReplaced`, no reconnect). A DIFFERENT
  identity is rejected and audit-logged: replace-by-anyone would let any
  leaked plugin credential hijack any handler.
- **A rejected plugin is refused with a message.** Its register frames are
  rejected before anything is installed — no router entries, no row touch
  beyond a quiet refusal counter (`rejected_attempts`,
  `last_rejected_at`, no event) — and the error frame carries the
  verdict, which the SDK surfaces terminally (`ErrRegistrationRejected`)
  instead of reconnecting. The standard plugins list hides rejected rows;
  the admin lifts the filter to audit the counter and can rehabilitate
  with approve (rejected → approved is the single step; there is no
  rejected → pending).
- **The server decides attachment; supervisors keep processes alive.**
  A plugin is *attached* only when its row reads approved and enabled.
  Anything else registers *dark* — the full announcement (handlers,
  proposed schema, permissions manifest) still reaches the registry so
  the admin sees what is being asked, but the router learns no handlers
  and subscriptions are refused, so no work ever reaches it. The two
  dark reasons are `pending` (awaiting the trust verdict) and `disabled`
  (the operator switch is off); the `registered` ack carries
  `attached`/`reason` so the SDK can say why it is idle, and the SDK
  stays up through a dark ack. The subscription refusal and the
  unnamed-registration refusal carry the same distinction, so a log that
  loops "not approved" means approve, and one that loops "disabled"
  means enable; the Plugins page title and status line read "disabled"
  for the latter. A verdict or switch change travels down
  the registration socket as a non-terminal `reattach` frame: the plugin
  re-registers at once and lands attached or dark according to the row,
  with no process exit — so systemd, the dev supervisor, a container
  restart policy, or nothing at all behave identically, because none of
  them is part of the enforcement. `kill` and `restart` still need a
  supervisor: `POST /plugins/kill {"id":...}` sends a terminal `shutdown`
  frame down the same connection — the SDK returns `ErrShutdown` instead
  of reconnecting, the process exits non-zero, and the supervisor starts
  a fresh one. Named plugins send a periodic `heartbeat` on the same
  connection; the server stamps `last_seen_at` per beat with no event.
  On Linux the SDK attaches a self-sampled state-of-health payload which
  the server records as rows in the `PluginHealth` series table (queried
  via `pluginHealthSeries` — the plugins page's charts); a plugin may
  additionally set `Plugin.HealthExtra` to report per-card GPU readings
  as `gpu.<card>.<field>` rows. A misconfigured plugin registers anyway:
  exiting on missing configuration turns a plugin into a silent crash
  loop with nothing in the GUI to say why the card never appeared, so a
  plugin that cannot do its job still connects and registers — with **no
  handlers** (so routing never reaches it) and a status of
  `needs-configuration` plus the reason, recorded on its `Plugins` row
  (`plugin.RunUnconfigured`). **Configuration faults** (a variable
  unset, a value the plugin cannot interpret) never fix themselves, so
  report them; **operational faults** (database not up yet, network down)
  do fix themselves, so keep exiting non-zero and let the supervisor
  retry. Credentials are the exception that stays fatal.
- **A remote plugin's key expires and is renewed on the socket.** An enrolled
  key carries an `expires_at` about 90 days out; when it falls inside seven
  days the server mints a replacement, delivers it as a `credentials` frame
  down the registration connection, and retires the old key ten minutes
  later. Rotation is automatic at registration and daily on the heartbeat,
  or on demand via `POST /plugins/rotate`. Bootstrap keys never rotate —
  they vanish with the boot instead.
- **Split along risk, not domain size.** A latency-sensitive read path
  other surfaces depend on should not share a process with long-running
  risky work (LLM loops, spawned builds) — a wedged batch job must not
  take down reads, and iterating on the risky half must not redeploy the
  stable half.

## Card and page views

A plugin serves glimmer views for the operator GUI as files: one
`<kind>.glimmer.go` file per kind it renders under `cards/` or `pages/`
— real glimmer files, parsed never executed (see [Plugin view
files](plugins/views.md) for the full contract: `//go:build ignore`,
layout in `Build()`, data wires in a `Bindings` const, the plugins page
mounting kind `"status"` as the card view). The designer lists
configured view folders (`ViewDirs`) and edits them as normal glimmer
files.

## Declared future (not yet built)

- **Payload schemas.** Handler request/response bodies are JSON by
  protocol today, hand-agreed between plugin and clients. The plan is a
  manifest per plugin declaring each handler's request/response schema,
  with typed client/server stubs generated from it.
- **Converge helper in the SDK** formalizing the ensure-by-natural-key
  pattern.

---

## The reference plugins

Live, copyable templates under [`plugins/`](../../plugins/). Each has a
context page under [`docs/kb/plugins/`](plugins/index.md) — the plugin's
contract; the code below is the worked example.

| Plugin | What it shows |
|---|---|
| [`git`](../../plugins/git/) | reverse-RPC `Handle`, `ModeExclusive`, identity-from-envelope for commit authorship; a git-backed file backend |
| [`wiki`](../../plugins/wiki/) | composes *another plugin* (reads files via the git plugin), serves a derived sidebar tree; no DB tables |
| [`search`](../../plugins/search/) | `ModeExclusive`, a plugin-owned database (vectors in Postgres via pgvector 0.8.0+), hybrid semantic + keyword search and AI summarize |
| [`chat`](../../plugins/chat/) | transcripts and model turns (`chat.models`, `chat.openai.*`) on a default seat and an optional strong tier, the assistant row filled in place; plus `transcribe`, an optional in-process speech model that never takes chat down |
| [`comms`](../../plugins/comms/) | a plugin-owned schema fragment (contacts, message log, recipients, mailboxes), an IMAP poll loop, replies filed as external ticket comments, and an `OnEvent` subscription for mention mail |
| [`relay`](../../plugins/relay/) | durable postponement over one at-least-once queue; tickets stay the human interface |
| [`accounting`](../../plugins/accounting/) | `ModeExclusive` domain plugin with a proposed schema fragment and idempotent money handlers |

These are the smarts the server refuses to hold. omni gives them a verified caller, a
scoped view of the data, and a billing quota — and otherwise stays out of the way.

The complete-intelligence suite (`mci`) demonstrates the taxonomy at full
size: one resident plugin (`mci serve`) folding several concerns under a
single identity, a bridge (a per-session stdio MCP server that is *not* a
plugin), and tooling (seeders plus catalog context tooling) — the same
resident / bridge / tooling split this page opens with.

## See also

- [Plugin view files](plugins/views.md) — cards/pages, `Build()` + `Bindings`, the designer contract.

- [Philosophy](philosophy.md) — why domain logic lives here and not in the engine.
- [Quotas & rate limits](quotas-and-rate-limits.md) — the quota in the envelope, and
  the rate limiter a plugin shares with every caller.
- [Subscriptions & events](subscriptions-and-events.md) — the event fields `OnEvent`
  subscribes to and `Publish` emits onto.
- [Permissions & scoping](permissions-and-scoping.md) — the RBAC/ABAC system a plugin
  is an ordinary principal in.
- [Plugin-owned schema](plugin-schema.md) - fragments, ownership rules, and the
  proposal flow for a plugin's own tables.
