# OpenAI-compatible API

omni serves two OpenAI-shaped routes, relayed to the chat plugin through
the same in-process relay `/plugin/` and `/mcp` use
(`PluginHTTPHandler.Call`). The server learns nothing about models: it
terminates the client's omni credential, frames the request, and relays
the plugin's reply. All model, search and tool work happens in the chat
plugin.

## Routes

- `POST /v1/chat/completions` — relayed to `chat.openai.completions`.
  The request body is passed through unchanged; only its `stream`
  boolean is read, to decide framing. With `stream` not `true`, the
  plugin's `status` and `body` are written back as-is. With
  `stream: true`, a reply carrying a `stream_id` is answered as
  `text/event-stream` (see Streaming below); a reply without one is
  written back as-is (the plugin refused to stream).
- `GET /v1/models` — relayed to `chat.openai.models`. The reply's
  `status` and `body` are written with
  `Content-Type: application/json`.

Both routes sit behind `authenticator.Middleware` (the same API-key and
JWT identity as `/query`) and outside the query rate limiter. Sign in
with an omni credential: an API key or a session/JWT, presented exactly
as for any other omni route. There is no separate chat credential.

The caller needs the `invoke handler:<name>` grant for the handler
being called (`chat.openai.completions` or `chat.openai.models`); the
caller's identity, quotas and delegated token apply exactly as for any
plugin call.

## Conversation header

`POST /v1/chat/completions` accepts an optional `X-Omni-Conversation`
request header. Its value is passed to the plugin as `conversation`
(empty when the header is absent).

## Plugin contract

The four handlers the chat plugin registers, and the bodies exchanged
with them:

- `chat.openai.models` — request `{}`; reply
  `{"status": <int>, "body": <JSON>}`.
- `chat.openai.completions` — request
  `{"request": <the client's JSON body, unchanged>, "conversation": "<X-Omni-Conversation value, or empty>"}`.
  Reply for a request whose `stream` is not `true`:
  `{"status": <int>, "body": <JSON>}`. Reply for `stream: true`:
  `{"status": 200, "stream_id": "<id>"}` when it streams, or
  `{"status": <int>, "body": <JSON>}` when it refuses.
- `chat.openai.completions.next` — request
  `{"stream_id": "<id>", "after": <int>}`; reply
  `{"events": ["<JSON text>", ...], "next": <int>, "done": <bool>}`.
  `after` starts at 0 and each call passes the previous reply's `next`.
  The plugin holds a call for up to 20 seconds when it has nothing new,
  then answers with no events.
- `chat.openai.completions.cancel` — request
  `{"stream_id": "<id>"}`; reply `{}`.

`chat.openai.completions` gets a 10-minute budget in
`pluginShim.Timeouts` (a non-streamed completion waits for the whole
answer); the other three keep the default budget.

## Streaming

When the completions reply carries a `stream_id`, omni answers `200`
with `Content-Type: text/event-stream` and loops on
`chat.openai.completions.next`, writing each event as
`data: <event>` followed by a blank line and flushing after each
batch. When `done` is true it writes `data: [DONE]` and ends. When the
client goes away, or a `next` call fails, omni calls
`chat.openai.completions.cancel` once with the stream id and stops.

## Errors

Errors the relay itself produces use the OpenAI error shape
`{"error": {"message": ..., "type": "omni"}}`:

| Situation | Status |
|---|---|
| Not authorized to invoke the handler | 403 |
| No plugin registered for the handler | 503 |
| Relay timeout | 504 |
| Request too large for the plugin connection | 413 |
| Plugin error | 502 |

A plugin's own `status` and `body` are relayed unchanged.
