# Plugin SDK + reference plugin

## Context

Plugins are the third tier of the architecture: dumb client + dumb
server + smart plugins. The codegen server exposes a runtime
IR-driven GraphQL API; the plugin pattern is "a Users row with
`kind='plugin'`, an API key, subscribes to events over
graphql-transport-ws, mutates back over HTTP."

The only existing example today is
[codegen/plugins/hello-world/main.go](../../plugins/hello-world/main.go) —
~75 lines, HTTP-only, no subscription support, no helpers. It proves
the auth + HTTP loop but does nothing close to what real plugins
need (workflow automation, periodic batches, webhook receivers).

This plan ships an SDK + a reference plugin that actually exercises
the workflow FSM — the user's stated goal of "verify a plugin will
work." The SDK reduces a new plugin from "wire up auth, HTTP,
graphql-transport-ws, reconnection, dedup, error handling from
scratch" to "import the SDK, write a handler function, hand it to
`plugin.Run(ctx, handler)`."

## Confirmed decisions

These are inputs, not open questions:

1. **Plugins are unprivileged.** A plugin is a `Users` row with
   `kind='plugin'`, authenticated by an API key, talking to the
   server over the same GraphQL surface as any other client. No
   special protocol, no backdoor.
2. **SDK lives in `codegen/plugin/`** as a top-level importable
   package. External Go programs do `import
   "example.com/garnish/codegen/plugin"`.
3. **SDK consumes the Op-as-type pattern** once it's formalized in
   the client-architecture plan. Until then, SDK methods take
   raw GraphQL strings + vars maps (same as
   [hello-world](../../plugins/hello-world/main.go)
   does today). When Op-as-type lands client-side, the SDK gains
   typed wrappers without breaking existing plugins.
4. **The graphql-transport-ws client implementation in
   [gqlsource/subscribe.go](../../../gqlsource/subscribe.go) is the
   reference** for the subscription path. The SDK can either share
   code via a new common package, or port the implementation. Either
   way, behavior must match what the engine's
   [internal/engine/websocket.go](../../internal/engine/websocket.go)
   expects.
5. **Idempotency is the plugin author's responsibility**, with an
   SDK-provided helper. The eventbus doesn't dedupe; the SDK
   exposes a "remember last `updated_at` per resource" helper plus
   guidance to use it.
6. **Plugin registry / health is deferred.** It's nice to have but
   not blocking the architecture verification. Phase 5 if needed.

## Phases

Each phase is independently shippable. Phases 1 + 2 are the
minimum-viable scope to verify the architecture; the rest is polish
that can land later.

### Phase 1 — Plugin SDK package

The bulk of the work. Establishes the SDK surface.

- `codegen/plugin/client.go`:
  - `type Client struct { endpoint, apiKey string, http *http.Client }`
  - `NewClient(endpoint, apiKey string, opts ...Option) *Client`
  - `(c *Client) Execute(ctx, query string, vars map[string]any) (json.RawMessage, error)`
  - Helper: `(c *Client) Mutation(ctx, query string, vars, into any) error`
    — decodes into typed result struct.
  - Standard error types: `TransportError`, `GraphQLError` (so
    callers can `errors.Is`).
- `codegen/plugin/subscribe.go`:
  - `type Subscriber struct { ... }`
  - `(s *Subscriber) Subscribe(ctx, subscriptionField, filter map[string]any, handler func(eventbus.Event) error) error`
  - Internally: opens graphql-transport-ws connection, handles
    connection_init/ack, sends subscribe, dispatches `next`
    messages to handler, reconnects on drop with exponential
    backoff capped at 30s.
  - Reuses or ports
    [gqlsource/subscribe.go](../../../gqlsource/subscribe.go)'s
    implementation. Cleanest: extract the WS client into a new
    package `codegen/plugin/internal/wsclient/` that both
    garnish (via gqlsource) and the SDK consume. Avoids
    independent drift.
- `codegen/plugin/auth.go`:
  - `LoadFromEnv() (endpoint, apiKey string, err error)` —
    reads `CODEGEN_ENDPOINT` / `CODEGEN_API_KEY`, same convention
    as hello-world.
  - `LoadFromFile(path) (...)` — reads a yaml/toml config file
    for plugins that run in environments without env vars.
- `codegen/plugin/dedup.go`:
  - `type Deduper struct { ... }` — in-memory map of
    `resourceID → last_updated_at`. `(d *Deduper) Seen(event)
    bool` returns true if this event's `updated_at` is older or
    equal to what's already been processed.
  - Idiom: handler wraps `if dedup.Seen(event) { return nil }` as
    the first line.
- `codegen/plugin/run.go`:
  - `Run(ctx, client, subscriber, handler) error` — the
    convenience entry point. Connects subscriber, loops
    handler, returns on ctx cancel.
- `codegen/plugin/plugin.go`:
  - The top-level `Plugin` struct that bundles `Client`,
    `Subscriber`, and `Deduper`. Builder for one-line setup:
    ```go
    p, err := plugin.New(plugin.FromEnv())
    p.OnEvent("ticketsEvents", filter, handler)
    p.Run(ctx)
    ```
- Tests:
  - Unit tests for each piece (mock HTTP server, mock WS).
  - Integration test in `codegen/tests/plugin/` that stands up a
    real server, registers a Users row with `kind='plugin'`,
    issues an API key, runs the SDK against the live engine,
    asserts events flow.

**Scope cost**: 4-6 days.
**Risk**: medium. The WS reconnection + dedup correctness is the
fiddly part; graphql-transport-ws subprotocol edge cases bite if
not careful. Mitigation: share the WS implementation with
gqlsource via the new `wsclient` internal package — one impl, one
set of tests.

### Phase 2 — Reference plugin (workflow CI runner)

The proof that the architecture works end-to-end.

- New plugin at `codegen/plugins/ci-runner/main.go`.
- Behavior:
  - Subscribes to `ticketsEvents` filtered by `eventType`.
  - When a ticket transitions into a state named
    `awaiting_ci_run` (via a `WorkflowTransitions` row with
    `actor_kind=plugin`), the plugin:
    1. Fetches the full ticket via `GetTicket` query.
    2. Simulates CI: sleeps 5-10 seconds, picks pass/fail
       randomly (weighted 80/20 pass).
    3. Issues an `updateTickets` mutation that transitions the
       ticket to `ci_passed` or `ci_failed` (state IDs looked
       up via `workflowStates(filter: {name: $name})`).
  - Logs every event seen and every mutation issued.
- Registration steps in the plugin's README:
  - SQL or admin UI to insert the `Users` row with
    `kind='plugin'`, name `ci-runner`.
  - SQL or admin UI to issue an `ApiKeys` row for that user.
  - Set up the workflow template with states `triaged`,
    `awaiting_ci_run` (kind=plugin), `ci_passed` (kind=terminal),
    `ci_failed` (kind=terminal).
  - Run the plugin: `CODEGEN_ENDPOINT=... CODEGEN_API_KEY=... go
    run .`
- Smoke test (manual): create a ticket via the garnish Tickets
  page, manually move it to `awaiting_ci_run`, observe the plugin
  in another terminal acting on it and moving the ticket to
  `ci_passed` or `ci_failed` within ~10 seconds.

**Scope cost**: 1-2 days.
**Risk**: low. The hard parts are in the SDK; this is just
business logic that exercises it.

### Phase 3 (OPTIONAL POLISH) — Scaffold command

Speeds up future plugin authoring.

- `codegen/cmd/codegen-newplugin/main.go`:
  - `codegen-newplugin foo` creates `plugins/foo/` (or
    a user-specified directory) with:
    - `main.go` — boilerplate using `plugin.New(plugin.FromEnv())`
      with a handler stub commented out
    - `go.mod` — properly initialized
    - `README.md` — registration steps, env vars, run command
- One-shot tool; doesn't watch or regenerate.
- Tests: scaffold to temp dir, run `go build` on the output,
  assert success.

**Scope cost**: 1 day.
**Risk**: low.

### Phase 4 (OPTIONAL POLISH) — Testing harness

Lets plugins be unit-tested without a real engine.

- `codegen/plugin/plugintest/`:
  - `type StubServer struct { ... }` — implements the Client and
    Subscriber surfaces. Records mutations issued, dispatches
    canned events.
  - `(s *StubServer) FireEvent(e eventbus.Event)` — pretend
    the engine emitted this event.
  - `(s *StubServer) Mutations() []RecordedMutation` — what the
    plugin did in response.
- Pattern: test the handler function in isolation against the
  stub. The Plugin/Run loop is left to integration tests.

**Scope cost**: 1-2 days.
**Risk**: low.

### Phase 5 (DEFERRED) — Plugin registry / health

Operational visibility — out of scope for verification, useful
later.

- Plugins heartbeat to the server on a schedule (or the server
  tracks "last seen on subscription").
- A `Plugins` view (table or computed) shows what's connected.
- The garnish admin UI can render "ci-runner: connected, last
  event 3s ago" / "ci-runner: disconnected for 5 minutes."
- Deferred because the SDK works without it; users who need
  monitoring add it ad-hoc until pressure justifies first-class
  support.

## Architecture sketch

```
┌──────────────────────────────────────────────────────┐
│  user's plugin (e.g. ci-runner/main.go)              │
│                                                      │
│  func main() {                                       │
│    p, _ := plugin.New(plugin.FromEnv())              │
│    p.OnEvent("ticketsEvents",                        │
│      map[string]any{"eventType": "tickets.updated"}, │
│      handleTicketUpdated)                            │
│    p.Run(ctx)                                        │
│  }                                                   │
└──────┬───────────────────────────────────────────────┘
       │
       ▼
┌──────────────────────────────────────────────────────┐
│  codegen/plugin/  (the SDK)                          │
│    Plugin → bundles Client, Subscriber, Deduper      │
│    Client → HTTP queries/mutations                   │
│    Subscriber → graphql-transport-ws + reconnect     │
│    Deduper → in-memory last-updated_at per resource  │
└──────┬──────────────────────────┬────────────────────┘
       │                          │
       ▼                          ▼
┌──────────────────────┐   ┌─────────────────────────────┐
│  codegen server      │   │  codegen server             │
│  /query (HTTP)       │   │  /subscriptions (WS)        │
│  GraphQL mutations   │   │  graphql-transport-ws       │
└──────────────────────┘   └─────────────────────────────┘
```

## Critical files

Existing files referenced:
- [codegen/plugins/hello-world/main.go](../../plugins/hello-world/main.go)
  — current example; will be replaced or supplanted by ci-runner.
- [codegen/internal/eventbus/event.go](../../internal/eventbus/event.go)
  — Event payload shape the SDK delivers to handlers.
- [codegen/internal/engine/websocket.go](../../internal/engine/websocket.go)
  — server-side WS implementation; SDK client must match.
- [gqlsource/subscribe.go](../../../gqlsource/subscribe.go) (in
  garnish) — reference WS client implementation to share or port.
- [codegen/internal/auth/apikey.go](../../internal/auth/apikey.go)
  — server-side auth the SDK pairs with.
- [codegen/docs/plugin-development.md](../plugin-development.md)
  — needs major update once SDK lands.

New files:
- `codegen/plugin/client.go`, `subscribe.go`, `auth.go`,
  `dedup.go`, `run.go`, `plugin.go`, `error.go`.
- `codegen/plugin/internal/wsclient/` — shared WS implementation
  (extracted from gqlsource/subscribe.go).
- `codegen/plugin/plugintest/server.go`, `recorder.go` (Phase 4).
- `codegen/cmd/codegen-newplugin/main.go` (Phase 3).
- `codegen/plugins/ci-runner/main.go` (Phase 2).
- Rewritten `codegen/docs/plugin-development.md`.

## Verification

**Phase 1**: `go build ./... && go test ./...` clean. Each SDK
piece has unit tests using mock HTTP/WS. An integration test in
`codegen/tests/plugin/` exercises the full client+subscriber
loop against a live test server.

**Phase 2**: End-to-end manual smoke (the verification the user
actually cares about):
1. Stand up the codegen server with the ticketing tables.
2. Register a workflow template with the four states + transitions
   as described above.
3. Insert a Users row `kind='plugin', name='ci-runner'` and an
   ApiKeys row for it.
4. Start the ci-runner plugin with the env vars set.
5. Open garnish, go to the Tickets page, create a ticket in the
   group, apply the template.
6. Move the ticket to `awaiting_ci_run` via the page's transition
   button.
7. Watch the plugin terminal log the event, "running CI...",
   and the mutation.
8. Refresh the Tickets page; ticket is in `ci_passed` or
   `ci_failed`.

If that loop closes, the architecture is verified.

**Phase 3**: Scaffold a new plugin, run `go build`, observe
clean output.

**Phase 4**: Unit-test the ci-runner handler with the stub
server, assert correct mutations.

## Open risks

- **Shared WS implementation drift.** If the SDK and gqlsource
  independently reimplement graphql-transport-ws, behaviors diverge
  (especially around reconnection, ping/pong, close codes).
  Mitigation: extract to `wsclient` package, used by both.
- **Plugin idempotency.** Events can be redelivered after
  reconnect; the engine doesn't sequence-number them. The Deduper
  helper handles common cases, but a plugin that fires
  side-effects (sends Slack, charges card) on every event without
  using Deduper will double-act on reconnect. Mitigation: document
  the pattern loudly; consider making Deduper-or-explicit-opt-out
  a Run() requirement to surface the decision.
- **Long-running handlers.** A handler that takes 30 seconds
  blocks the subscriber from processing the next event. Real
  plugins should hand work off to goroutines or queue it. The
  SDK should at minimum log when a handler exceeds 1s.
- **API key management.** This plan doesn't address rotation,
  scoping, or expiration. Plugins use the same ApiKeys table as
  any other client. Future work if multi-tenant plugin hosting
  becomes a thing.
- **Subscription filter limitations.** Filters work at the event
  level (group_id, event_type), not row-content. Per the server
  plan M10. A plugin that wants "only tickets where priority=high"
  has to subscribe broadly and filter in code.

## What this plan deliberately doesn't include

- **Multi-tenant plugin hosting.** This plan covers
  developer-written plugins running as separate processes. A
  hosted "upload your plugin code" model is its own product;
  out of scope.
- **Hot reload.** Each plugin is a Go program; rebuild and
  restart to pick up changes.
- **Cross-plugin coordination.** Two plugins watching the same
  state can race. Out of scope; plugin authors handle it.
- **Plugin discovery from the UI.** The garnish UI doesn't list
  running plugins. Phase 5 / future work.
- **Webhook bridge.** A "convert this webhook into a plugin
  event" service is appealing but separate.

## How a fresh session picks this up

1. Read this file end to end.
2. Read [codegen/plugins/hello-world/main.go](../../plugins/hello-world/main.go)
   to understand the starting point.
3. Read [codegen/internal/eventbus/event.go](../../internal/eventbus/event.go)
   for the Event payload shape.
4. Read [gqlsource/subscribe.go](../../../gqlsource/subscribe.go)
   (in garnish) for the WS client to extract or port.
5. Read [codegen/internal/engine/websocket.go](../../internal/engine/websocket.go)
   for the server-side WS protocol to match.
6. Start Phase 1 with the SDK. Within Phase 1, do the HTTP
   `Client` first (smallest piece), then `Subscriber`, then the
   `Plugin` aggregator.
7. Phase 2 is the verification — don't ship Phase 1 without
   landing the ci-runner integration smoke.
8. Phases 3-4 are optional polish. Land them based on whether the
   first user (you) needs them.

Commits reference this plan:
`plugin-sdk Phase 1: client + auth`,
`plugin-sdk Phase 1: subscriber`,
`plugin-sdk Phase 2: ci-runner reference plugin`, etc.

There are no architecture decisions left at the plan level — the
"Confirmed decisions" section settled them. Per-phase choices
(exact field names, retry policy, error message wording) are at
the implementer's discretion guided by existing conventions.
