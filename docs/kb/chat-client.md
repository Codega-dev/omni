# Chat client: package omnichat

Package `example.com/omni/omnichat` is the client side of omni's
chat: what a glimmer application needs to chat through omni
without owning a GraphQL client or re-implementing conversation
bookkeeping. garnish's `app/chatloop` holds the same behaviour
today; this package is the shared copy other omni plugins ship
their glimmer screens from. It imports no garnish package and
builds for the browser (`GOOS=js GOARCH=wasm`).

A conversation is a Conversations ticket; its thread is the
ticket's `TicketComments` rows with `TicketCommentTurns` facts
beside them. See [plugins / chat](plugins/chat/chat.md).

## Supplying a Transport

The package never owns a GraphQL client. An application supplies
one:

```go
type Transport interface {
    Query(ctx context.Context, query string, vars map[string]any, into any) error
    PluginCall(ctx context.Context, handler string, body any) (json.RawMessage, error)
    Upload(ctx context.Context, name, mime string, data []byte) (fileID string, err error)
}

// Subscriber is the optional subscription channel. A Transport
// that implements it additionally can watch server-run turns.
type Subscriber interface {
    Subscribe(ctx context.Context, query string, vars map[string]any, onEvent func(json.RawMessage)) error
}
```

`Config` pairs it with the server address and the person's
credential:

```go
type Config struct {
    Origin    string // server address without a path; /v1 and /mcp are added
    Bearer    string // the person's credential
    Transport Transport
}
```

`Query` runs a GraphQL document and unmarshals its data into
`into`; `PluginCall` invokes a plugin handler and returns its raw
reply; `Upload` stores one file and returns its file id. A
`Transport` that also implements `Subscriber` additionally runs
GraphQL subscriptions: `Subscribe` runs one until `ctx` ends,
calling `onEvent` for each event. Existing transports without a
subscription channel still satisfy `Transport`; they just do not
get live server rows during a turn. A fake `Transport` (with a
`Subscriber` implementation) therefore exercises the whole package
without a server.

## Conversations: Store

`NewStore(cfg)` returns a `Store`:

- `Create(ctx, title)` — files a conversation through
  `chat.conversation.create` and returns its id.
- `List(ctx)` — the person's ten most recently updated
  conversations that are not archived, newest first. The first
  `List` in one process for one person calls
  `chat.conversations.import` once and waits for it, so the list
  includes conversations copied from the old chat tables. The
  import runs at most once per person per process, shared across
  every `Store` built from the same `Config`.
- `ListOpen(ctx, scope)` — the conversations open in a scope, in
  tab order.
- `SetOpen(ctx, id, scope, order)`, `Rename(ctx, id, title)`,
  `Archive(ctx, id)`. Archive is refused while a turn is
  streaming, with an error saying to stop the reply first.
- `Load(ctx, id)` — returns a `History`: `Messages` is the
  conversation as the model must be sent it (user, assistant with
  tool calls, tool, in thread order), built with the plugin's
  matching rule: streaming rows, error rows (whatever their text),
  and stopped rows with empty text are left out, and a stopped row
  with text stays as an assistant message. `Rows` is what the Chat
  shows (person, assistant, thinking, system, tool and approval rows in
  thread order, a tool row's `Meta["status"]` from its outcome, a tool
  row's `Detail` holding its arguments and output, `Meta[MetaFiled]`
  when the output created rows, and an approval row's
  `Meta["proposal"]` with `Meta["decision"]` empty while pending and
  `allow` or `deny` once the comment is resolved),
  and may keep error and stopped rows for display.

`Conversation` is `{ID, Title, OpenScope, TabOrder}`.

## The `filed` meta

`const MetaFiled = "filed"`. A tool row for a call to the tool
named `mutate` whose result created rows carries
`Meta[MetaFiled]` with the comma-joined ids — in `History.Rows`
and in live tool results alike. The rule (garnish's
`app/chatloop/filed.go`): the result text is the JSON of the
GraphQL response's `data`; every top-level field whose value is an
object or an array of objects carrying an `id` contributes those
ids, in order. A result that is not JSON, or that creates no
rows, carries no `filed` entry.

## Tools: NewToolSource

`NewToolSource(cfg)` returns an `llmchat.ToolSource` over omni's
`/mcp` as the person: `initialize` once, `tools/list` kept for
the source's life, `tools/call`. An `isError` result is returned
as text with `IsError` true.

**Approval rule:** a tool's `NeedsApproval` is false only when
the server reports it read-only (`annotations.readOnlyHint`) and
its owner (`_meta` `omni/owner`) is `omni`, `mci` or `search`.
An absent hint means it writes, so it needs approval. An application
whose chat is there to read one plugin's data names that plugin too,
`NewToolSource(cfg, "wiki")`, so that the person is not asked before
every page that is read; its writing tools still ask.

## Models

`Models(ctx, cfg)` returns omni's `/v1/models` through
`llmchat.Client`.

## Service: one per chat tab

`NewService(cfg)` returns a `Service` implementing
`inputs.ChatService`, wrapping one `llmchat.Session` bound to
`/v1`:

- `Usage(ctx)` — how full the conversation is and what it cost, from
  the chat plugin's `chat.conversation.usage` (`Store.Usage` for any
  conversation).
- `SetMaxToolCalls`, `SetMaxToolResult`,
  `SetSystem`, `SetTools`, `SetApprover`, `SetMaxSteps`,
  `SetDefaultModel` — passed to the session.
- `ConversationID()` — empty until a conversation exists.
- `SubscribeConversationOpened(fn)` — called with the id and
  title when `Respond` creates a conversation.
- `Open(ctx, id)` — loads a stored conversation, primes the
  session, returns the rows to show.
- `Reset()` — forgets the conversation; the next message starts
  a new one.
- `Stop(ctx)` — calls `chat.conversation.stop` for the current
  conversation; nil when there is none. For an `mci/` model's turn it
  calls `mci.chat.stop` with `{ticketId}` instead.
- `Decide(ctx, proposalID, allow)` — answers a server approval for
  the current conversation: `mci.chat.approve` with
  `{ticketId, proposalId, allow, remember: false}`.
- `Respond(ctx, req, sink)` — with no conversation yet, creates
  one titled from the message's first line (cut to 40 runes, as
  `TitleOf` does) and publishes it; sets the
  `X-Omni-Conversation` header; delegates to the session. Image
  attachments are uploaded through `Transport.Upload`, once each, and
  sent as `omni-file:<file id>`. When the context is cancelled it also
  calls `Stop`, so pressing Stop in the Chat stops the saved
  turn.

### Server-run turns: `mci/` models

For a model id starting with `mci/`, the server runs the tools and
writes tool and approval rows to the conversation while the turn
runs. `Respond` watches the conversation's turn rows through the
`Subscriber` interface (when the `Transport` implements it) and
merges those rows into the sunk `Rows`,
in thread order and before the assistant text of the reply in
progress: tool rows (status from `toolOutcome`, arguments and
output in `Detail`, `Meta[MetaFiled]` when the row has filed ids)
and approval rows (`ChatRoleApproval`, `Meta["proposal"]` the
proposal id, `Meta["decision"]` empty while pending, `allow` or
`deny` once the comment is resolved). Watching stops when the turn
ends. For other model ids no subscription is opened. The same rows
appear in `Store.Load`'s `History.Rows` after the turn.

## See also

- [plugins / chat](plugins/chat/chat.md) — the server side.
- [OpenAI API](openai-api.md) — `/v1` and the conversation header.
- [MCP](mcp.md) — `/mcp`, tool annotations and owners.
