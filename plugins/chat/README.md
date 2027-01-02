# chat plugin

Transcripts and model turns. The interactive loop runs in the client;
this plugin is what the loop calls for a model reply, and it owns the
transcript. One flow: a completion through `/v1`
(`chat.openai.completions`), saved — when it names a conversation — as
a Conversations ticket's thread. The old session path
(`ChatSessions` / `ChatMessages`) is kept only so the conversations
import can read it.

## Flow

```
client → server  POST /v1/chat/completions  (chat.openai.completions)
server → plugin  rpc.request (+ verified identity + quota envelopes)
plugin → model   POST {seat endpoint}/chat/completions  (streaming, background)
plugin → server  (conversation only) draft rewrites on the turn row, then
                 the final body write and ticket idle → running → idle
client           polls chat.openai.completions.next / chat.conversation.stop
```

A plugin call has a 30-second budget the plugin cannot raise, so the
handler returns before the model answers. The reply is filled in **in
place** on the turn row's `draft_body`, rewritten at most every
300 ms; the comment's body is written exactly once, with the terminal
write — so a stop writes it once from the last draft and ends the row
`stopped`, and the restart sweep ends every orphaned ticket turn row
whose comment the plugin's own user wrote `error` (`interrupted by
restart`), writes its comment's body once from the last draft, and
moves a Conversations ticket back to `idle`. A row whose comment has
another author is left as it is, and its ticket is not moved.

A plugin calls omni as itself and bypasses `@personal`: every handler
checks that the conversation belongs to the caller and stamps `user_id`
itself on every row it writes.

### Saving a conversation

When `chat.openai.completions` receives a non-empty `conversation`, it
is a Conversations ticket id and the request is saved: new `user`
messages as the caller's comments, new `tool` messages as tool-result
comments with turn rows (outcome always `ok` through this path), the
reply comment and its streaming turn row under the plugin's key, draft
rewrites every 300 ms, the final write with model, tokens and cost,
`idle` → `running` → `idle` moves. Who writes what under which key:
the ticket create, the person's comments and their attachments run
**as the caller** (`plugin.AsCaller`), under the caller's
`[chat_user]` grants; the reply comment, every turn row, the draft
rewrites, the terminal body write, the state moves and the model
record run **under the plugin's own key**. Each tool result is the
person's comment carrying the output (cut to 64 KiB) with its turn row
beside it.

## Tables

`ChatSessions` and `ChatMessages` are kept for the conversations import
only: no handler writes them any more. `ChatTurnRequests` (written only
by the plugin: `user_id`, `digest`, `system_prompt`, `turn_system`,
`tools`, `tools_digest`, `reasoning_effort`, timestamps) — see
`chat.dsl`. All three are `@personal(user_id)`; a client is granted
nothing on `ChatTurnRequests`.

A saved turn writes core's tables: the Conversations ticket (state and
model), TicketComments (the thread: the person's message and the
plugin's reply, group audience), TicketCommentTurns (one row per
comment a turn owns — role, status, `draft_body` and `thinking` while
streaming, tool facts, tokens, cost, error, and the nullable `model`,
`tier`, `request_id` and `finish_reason`) and TicketAttachments (the
files that rode along with a comment, `screenshot` for an image). The
turn request record (`ChatTurnRequests`) is shared, written under the
plugin's key.

### What a turn records

- A saved turn's reply row names its `model` and `tier` (`""` default,
  `strong`) from creation, so failed, stopped and interrupted rows
  still say which model they ran on.
- What was sent besides the transcript — the configured system prompt,
  the turn's system text, the tool definitions as sent and in order,
  and the reasoning effort — is one `ChatTurnRequests` row, stored once
  per person and distinct request (reused by `digest`, SHA-256 over
  exactly those four values) and pointed at by `request_id`. The
  transcript, model id, endpoint and key never enter the digest; the
  endpoint, key and user agent are never stored. A failure to record
  it is logged and the turn runs with `request_id` empty.
- A finished row carries the provider's `finish_reason`.
- A tool row's `outcome` (`ok` | `error` | `declined`) is written by
  the client.
- The thread itself is the TicketComments rows.
- The same facts live in TicketCommentTurns: the reply row names its
  seat (`model`, `tier`, `request_id`) from creation, so failed,
  stopped and interrupted rows still say which model they ran on; a
  finished row carries the provider's `finish_reason`; the streamed
  text is the row's `draft_body`.

System prompts and tool definitions live in rows private to the
person, like their messages.

## Handlers

| Handler | Request | Effect |
|---|---|---|
| `chat.models` | `{}` | `{ default, models: [{id, label}], tiers, vision, vision_tiers }` — `tiers` is `["strong"]` when the strong seat is configured, `[]` otherwise; `vision` is the configured `CHAT_VISION_MODELS` ids and `vision_tiers` the tiers whose seat's model takes images, both always arrays; `voice` (bool) and `voice_message` (string) say whether `transcribe` is registered and, when not, why |
| `chat.conversation.create` | `{ title?, model?, group_id? }` | as the caller: ensures the caller's personal group (named by `group_id` when given) and creates a Conversations ticket in it, default title `New chat`; returns `{ ticket_id }`. Refuses `NOT_ALLOWED` without a caller token or to a non-human identity |
| `chat.conversation.stop` | `{ ticket_id }` | stops the running turn on the ticket (body from the last draft, row `stopped`, state back to `idle`); answers `{}` when no turn is running |
| `chat.conversation.usage` | `{ ticket_id }` | how full the caller's conversation is and what the last question and all of them took: `{ context_tokens, context_limit, compact_at, compactions, turn, conversation }`, the last two `{ input_tokens, cached_input_tokens, output_tokens, calls, cost_usd }` with `cost_usd` null without a price |
| `chat.conversations.import` | `{ group_id? }` | as the caller: ensures the caller's personal group (named by `group_id` when given) and copies the caller's old chat sessions into Conversations tickets in it, once per session — see [Conversations import](#conversations-import); returns `{ copied, skipped, failed: [{session_id, messages, copied}] }`. Refuses `NOT_ALLOWED` without a caller token or to a non-human identity |
| `chat.conversations.pending` | `{}` | the operator's report on the import: `{ people: [{user_id, sessions, copied, pending}] }`, listing only the people with sessions still pending; reads under the plugin's own key. Not in `roles.txt`: operators run it |
| `transcribe` | `{ wav }` (base64 of a 16 kHz mono 16-bit PCM WAV, at most 8 MiB) | `{ text, seconds, model, words }`; `words` is an array of `{ text, start_ms, end_ms }`, always present (`[]` when nothing was heard); refuses a missing `wav` (`wav is required`) and any `file_id` (`inline audio only`). Registered only when the speech model loaded |
| `chat.openai.models` | `{}` | `{ status, body: { object: "list", data: [...] } }`: every configured model server's `/models` entries, passed through with a `CHAT_MODELS` label as the entry's `name` (cached 60 s; filtered to `CHAT_MODELS` plus the two seat models when `CHAT_MODELS` is set), falling back to the seat model (and `CHAT_MODELS` labels) when a server's list cannot be read. See [The OpenAI handlers](#the-openai-handlers) |
| `chat.openai.completions` | `{ request, conversation? }` | forwards the client's body to the server that listed the model (aliases `default`/`strong` map to the seats), with only the model, reasoning effort and streamed usage changes; non-streamed returns `{ status, body }`, streamed returns `{ status: 200, stream_id }`. Refuses 401 without a human caller, 429 over quota, 404 `model_not_found` |
| `chat.openai.completions.next` | `{ stream_id, after }` | `{ events, next, done }`: buffered upstream `data:` payloads after `after`, waiting up to 20 s for new ones; unknown or foreign streams answer `done: true` with no events |
| `chat.openai.completions.cancel` | `{ stream_id }` | `{}`: cancels the upstream call and forgets the stream (as does 60 s without a `next` call) |

At startup every ticket turn row still streaming whose comment the
plugin's own user wrote is ended `error` (`interrupted by restart`):
its comment's body is written once from the last draft, and a
Conversations ticket moves back to `idle`. A row whose comment has
another author is left as it is, and its ticket is not moved.

## Conversations import

The old session chats are copied into the ticket path, once, by
`chat.conversations.import`: each of the caller's `ChatSessions` rows
becomes a Conversations ticket in their personal group, and each
`ChatMessages` row beside it becomes one group-audience comment with
its facts in one `TicketCommentTurns` row. The chat user runs it from
their client; it refuses `NOT_ALLOWED` without a caller token, and
runs under the caller's grants like `chat.conversation.create`. Two
imports for one person run one after the other inside the plugin
process — the copy decides per session from the ticket it reads, and
two runs at once would both find the session not copied yet and write
it twice — while imports for different people do not wait on each
other.

What the copy writes, per session:

- The ticket, as the caller: the session's title (empty becomes
  `Untitled chat`), `model`, `open_scope` and `tab_order`, plus
  `source_session_id` naming the session and `source_created_at`
  keeping its original time (`created_at` cannot be set on create).
- One comment per message, in the copy order — `seq`, then
  `created_at`, then `id`: the person's own messages
  (`user`, `tool`) as the caller, the model's and the system's
  (`assistant`, `system`) under the plugin's key with the plugin's
  user as author; the message's content is the comment's body, and
  its attachments ride the comment (`screenshot` for an image,
  `other` otherwise), as the caller.
- One turn row per message, under the plugin's key: `turn` is the
  message's position in that copy order, from 1, so the thread order
  is the old order — seq 0 included — and every
  fact is copied as it stands — status, thinking, tool calls, tokens,
  cost, error, model, tier, request id, finish reason, outcome — with
  the message's original time in `source_created_at`. A message still
  `streaming` is copied as `stopped`: a row still streaming is not a
  live turn.

The copy is idempotent and resumable, and reads what is already done
from copied rows only — turn rows with `source_created_at` set: a
session whose ticket already holds as many copied turn rows as the
session has messages is skipped, and a session an earlier run left
part-way continues with the first message not yet copied, at the
ticket's copied-row count. A comment an earlier run wrote and left
without a turn row is given its turn row, not written a second time,
and an already-copied message's attachments are finished when an
earlier run broke off before them. A session whose ticket holds a turn
row that is not a copied one — a live row the person's continued chat
wrote — and whose copy is incomplete fails without writing anything:
the positions are taken. The reply counts what happened: `{ copied,
skipped, failed }`, with `failed` naming each session the copy could
not finish (`{session_id, messages, copied}`); a later run resumes it.

`chat.conversations.pending` is the operator's report on the import:
every person with old sessions, how many the copy has finished and
how many are still pending. A session counts as finished when a
Conversations ticket names it in `source_session_id` and holds as many
copied turn rows as the session has messages. It reads under the
plugin's own key — no caller token — and is not in `roles.txt`;
operators run it.

The old rows stay in place: the copy never writes or deletes
`ChatSessions` or `ChatMessages`. The tables are kept for the import
only; `chat.dsl` is unchanged.

## Permissions

`permissions.txt` is what the plugin holds under its own key: `write
aicalls`, and for the ticket path `read tickets`,
`read conversations`, `write conversations`,
`transition conversations`, `read ticketcomments`, `write
ticketcomments`, `read ticketcommentturns`, `write ticketcommentturns`,
`read ticketattachments` and `write ticketattachments` — plus `read
workflowstates`: the Conversations workflow's states resolve by kind
and name, the caller's grant need not reach the workflow tables, and
the plugin resolves the state names and ids itself.

`roles.txt` `[chat_user]` is what the caller holds: it invokes the
remaining handlers, reads `tickets`, and holds read/write/subscribe on
`conversations`, `ticketcomments` and `ticketattachments` plus
`transition conversations` — the person's ticket create, comments,
attachments and the import's caller-side writes run under these. It
deliberately has **no** `write ticketcommentturns` (read and subscribe
only): turn rows are the model's facts, written only by the chat
plugin under its own key — the import's turn rows included — and a
person holding the write grant could mark their own comment as an
assistant reply or rewrite cost and model.

## Seats and tiers

Two seats serve turns, each with its own endpoint, model, session
header, key and three prices (input, cached input, output):

- **default** — ordinary chat, a small, fast model.
- **strong** (optional) — `tier: "strong"`: garnish's design
  conversations ask for the tier, not a model; `CHAT_STRONG_ENDPOINT`
  and `CHAT_STRONG_MODEL` say which it is. Both keys empty means the
  deployment has no strong tier (production leaves them empty); one
  without the other registers the plugin as needs-configuration, naming
  the missing key.

`chat.models` still reports `tiers` (`["strong"]` when the strong seat
is configured, `[]` otherwise), so a client can ask whether a strong
seat is configured.

## The OpenAI handlers

`chat.openai.models`, `chat.openai.completions`, `chat.openai.completions.next`
and `chat.openai.completions.cancel` serve omni's `/v1` routes: the plugin
treats each seat's endpoint as a model server whose whole `/models` list is
offered, and forwards completion requests to the server that listed the
requested model (aliases `default` and `strong` map to the seats; an id
nobody lists is 404 `model_not_found`). The upstream body is the client's
with only three changes: the model replaced when it was an alias, the seat's
`reasoning_effort` added when the request has none and the seat is not
`default`, and `stream_options.include_usage` set for streamed requests. The
session header carries the `conversation` value, or a fresh id. Streamed
completions buffer each upstream `data:` payload as an event for `next`
(20 s wait, 60 s idle expiry, `cancel` cancels upstream); a mid-stream
failure ends the stream with one OpenAI error event. Usage is priced from
the model entry's `cost.text` prices when present, else the seat's ini
prices, and recorded as AI spend. These handlers write no ticket, comment
or turn rows unless the request names a `conversation` — see
[Saving a conversation](#saving-a-conversation).

## Saving a conversation

When `chat.openai.completions` receives a non-empty `conversation`, it is
a Conversations ticket id and the request is saved exactly as the ticket
path saves a turn: new `user` messages as the caller's comments, new
`tool` messages as tool-result comments with turn rows (outcome always
`ok` through this path), the reply comment and its streaming turn row
under the plugin's key, draft rewrites every 300 ms, the final write
with model, tokens and cost, `idle` → `running` → `idle` moves. The request's messages (without
`system`) must match the saved thread by role — skipping `error` rows
and empty stopped rows — or the request is refused 409
`conversation_mismatch`; a new `assistant` message is refused the same
way. A non-owner or non-Conversations ticket is 404
`conversation_not_found` with no upstream call; a running turn is 409
`conversation_busy`. A `user` message's `image_url` part with URL
`omni-file:<file id>` is recorded as an attachment, read as the caller,
and sent upstream as a `data:` URI (at most 8 per message, with the
one-line notes for a model that takes no images — by the model entry's
`modalities.input` / `architecture.input_modalities`, else
`CHAT_VISION_MODELS` — or an unreadable file). For a stream that named a
conversation, `chat.openai.completions.cancel` and the 60 second idle
rule end only the stream; `chat.conversation.stop` (`{"ticket_id"}`)
stops the running turn (body from the last draft, row `stopped`, state
back to `idle`), and answers `{}` when no turn is running.

A conversation that reaches three quarters of `CHAT_MAX_CONTEXT_TOKENS` has
its older messages summarised by the model before the next question is
answered. The thread keeps them; see "Long conversations" in
`docs/kb/plugins/chat/chat.md`.

## Images

`CHAT_VISION_MODELS` lists the model ids that take images (a default,
strong or offered id). A `user` message's `image/*` attachments are read as the caller
(`plugin.AsCaller`) and sent to such a model as OpenAI `image_url`
parts (at most 8 per message, user messages only). Any other MIME type
is ignored. Every image problem becomes a note on its own line and the
turn still starts: `[image <name> not sent:
model <model> does not take images]`, `[image <name> not sent: more than
8 images]`, `[image <name> could not be read]`.

## Cached tokens and pricing

The provider reads `usage.prompt_tokens_details.cached_tokens` into
`cached_input_tokens`, the part of `input_tokens` the provider served
from its cache (zero when the usage block has no detail). A turn costs,
at its seat's prices:

```
(input - cached) × input price + cached × cached-input price + output × output price
```

A zero cached-input price charges cached tokens at the input price, so
an install that sets none records what it did before. Zero input and
output prices record no spend.

## Configuration

`configs/chat-plugin.ini` (`/etc/omni/chat-plugin.ini` in production;
hint comments in the file); the keys (`CHAT_API_KEY`,
`CHAT_STRONG_API_KEY`) live in the secrets file, never the ini. Both
keys are optional: a seat with an empty key sends no `Authorization`
header, which is what a local model server wants. A cleared endpoint or
model registers the plugin as needs-configuration. The backend is one
OpenAI-style chat-completions wire shape: OpenCode Go's API by default,
OpenRouter and Gemini's compatible endpoint as config swaps.

Each seat also has a reasoning effort, `CHAT_REASONING_EFFORT` (default
seat) and `CHAT_STRONG_REASONING_EFFORT` (strong seat): `default`
(shipped; sends no `reasoning_effort` field), `none`, `low`, `medium` or
`high`, sent on every turn of the seat and changed only by restarting
the plugin with a new value. `CHAT_VISION_MODELS` (shipped empty) lists
the model ids that take images. For running a seat on ollama, including
what thinking costs a small local model, see "Running a seat on a local
model server" in `docs/kb/plugins/chat/chat.md`.

A local model as the default seat and an OpenCode Go model as the
strong seat (in `configs/chat-plugin.local.ini`, or
`/etc/omni/chat-plugin.ini`; placeholders in angle brackets):

```ini
CHAT_ENDPOINT = http://127.0.0.1:<port>/v1
CHAT_MODEL = <local-model-id>
CHAT_MODELS =
CHAT_SESSION_HEADER =
CHAT_INPUT_PRICE_PER_MILLION = 0
CHAT_OUTPUT_PRICE_PER_MILLION = 0

CHAT_STRONG_ENDPOINT = https://opencode.ai/inference/go/openai/v1
CHAT_STRONG_MODEL = <opencode-go-model-id>
CHAT_STRONG_SESSION_HEADER = x-opencode-session
CHAT_STRONG_INPUT_PRICE_PER_MILLION = <usd-per-million-input>
CHAT_STRONG_CACHED_INPUT_PRICE_PER_MILLION = <usd-per-million-cached-input>
CHAT_STRONG_OUTPUT_PRICE_PER_MILLION = <usd-per-million-output>
```

and in the secrets file only `CHAT_STRONG_API_KEY = <opencode-go-key>`
(the local default seat needs no `CHAT_API_KEY`).

## Transcription

`transcribe` runs NVIDIA's Parakeet TDT in-process on the CPU through ONNX
Runtime (`internal/parakeet`, `internal/audio`; cgo). The pinned model is
NVIDIA's parakeet-tdt-0.6b-v3 (the int8 export), distributed under
CC-BY-4.0. Adopt a new version by publishing a new release and changing
the manifest in `internal/voicemodel`; never change a published release.
The model comes from the release
`Codega-dev/omni-models` `parakeet-tdt-0.6b-v3-int8-1`, each file verified
against its pinned SHA-256.
Voice is optional: with no model source chat serves as usual without
`transcribe`, logs the reason once at start, and `chat.models` reports
`voice: false` with it. While a download runs (or is retried after a
failure) `transcribe` is registered but refuses until the model loads.
On a server with no internet access, copy the four files from the release
by hand and set `CHAT_VOICE_MODEL_DIR` to their directory.
Keys:
- `CHAT_VOICE_MODEL_DIR` — the directory of a model you supply yourself:
  the encoder, decoder, joiner graphs and `tokens.txt`.
- `CHAT_VOICE_DOWNLOAD` (default false) — download the pinned model into
  the plugin's state directory when no model directory is set; about
  670 MB once.
- `CHAT_VOICE_CONCURRENCY` (default 1) and `ORT_LIB_PATH`.
The plugin does not resample: the client converts to 16 kHz mono PCM16. See
[the context page](../../docs/kb/plugins/chat/chat.md#transcription).

## Run

```sh
go run . --endpoint http://localhost:8080/query
```

The plugin holds no API key: `plugin.Connect` bootstraps an ephemeral
one from the server on the same host, and nothing is read from the
environment. The model keys (`CHAT_API_KEY`, `CHAT_STRONG_API_KEY`),
when a seat has one, come from the plugin's secrets file; `--endpoint`, `--ca-file` and `--state-dir` are the only
other knobs.
