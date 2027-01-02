# plugins / chat

Part of [plugin context pages](../index.md). The chat plugin owns the
transcript and serves the model turn: the interactive loop runs in the
client, and this plugin is what the loop calls for a model reply.

## The shape of a turn

One flow: a completion through `/v1` (`chat.openai.completions`). A
plugin call has a 30-second budget the plugin cannot raise, so the
handler returns before the model answers and the work continues in the
background. When the request names a conversation, the worker streams
the reply into the reply turn row's `draft_body` **in place** —
rewritten at most every 300 ms, one terminal update (`done` with the
text, tool calls, token counts and cost, or `error` with the message)
at the end — and `chat.conversation.stop` cancels the worker and leaves
the row `stopped` with the text so far.

A server that is busy (429, 502, 503 or 504, before anything of the
answer streamed) is asked again, up to four times in all. The wait is what
its `Retry-After` header names, or half a second that doubles each time.
One that asks for more than 30 seconds, or for longer than the turn may
still take, is not asked again, and the turn fails with what it said. A completion without a saved conversation is passed on
as it is, status included: its client decides.

A plugin calls omni as itself and bypasses `@personal`. Every handler
therefore checks that the conversation belongs to the caller and stamps
`user_id` itself on every row it writes.

The old `ChatSessions` / `ChatMessages` session path is kept for the
conversations import only: no handler writes those tables any more, and
`chat.dsl` is unchanged.

## Tables

`ChatSessions`, one row per old conversation: owner (`user_id`),
display `title`, the `model` the last turn used, and two nullable
columns a client writes on its own sessions: `open_scope` (filterable;
where a client has the session open as a tab, a client-chosen key such
as `designer:myproject`; empty or null = not open) and `tab_order`
(sortable; position among the open tabs of `open_scope`, ascending).
Kept for the conversations import only.

`ChatMessages`, the old transcript in `seq` order: owning `session_id` and
`user_id`, `role` (`system` | `user` | `assistant` | `tool`), `status`
(`streaming` | `done` | `error` | `stopped`), `content`, `thinking`,
`tool_calls` (a JSON array on assistant rows),
`tool_call_id` (on tool rows), `input_tokens`, `cached_input_tokens`
(the part of `input_tokens` the provider served from its cache),
`output_tokens`, `cost_cents`, `error`, and five nullable columns that
say what a turn ran on and how it ended:

- `model` — the model id this assistant row's turn ran on; written
  when the row is created.
- `tier` — empty on new rows (the `model` says what answered); old rows
  may carry `strong`; written with `model`.
- `request_id` — `->ChatTurnRequests.id`; what was sent with this turn
  besides the transcript.
- `finish_reason` — the provider's finish reason for a finished
  assistant row (`stop`, `tool_calls`, `length`, ...).
- `outcome` — `ok` | `error` | `declined`; tool rows only, how the call
  ended. Written by the client.

`ChatMessages` also has a nullable `attachments` jsonb column: user
rows only, the files sent with the message as a JSON array of
`{file_id, name, mime}` (`file_id` is a `Files` row). The import reads
it; null or malformed JSON reads as no attachments.

`ChatTurnRequests`, written only by the plugin: owner (`user_id`),
`digest` (SHA-256 hex over the canonical form of the columns below),
`system_prompt` (the configured system prompt as sent; empty when none
was sent), `turn_system` (the turn's own system text as sent; empty
when none was sent), `tools` (the tool definitions exactly as sent to
the provider, in the order sent), `tools_digest` (SHA-256 hex over
`tools` alone; empty when no tools were sent), `reasoning_effort` (the
reasoning effort sent; empty when the field was not sent), and
timestamps. `user_id`, `digest` and `tools_digest` are filterable. A
client is granted nothing on it.

All three tables are `@personal(user_id)`. `ChatSessions` and
`ChatMessages` are kept for the import only; `ChatTurnRequests` is
still written by saved turns; `chat.dsl` is unchanged.

## What a turn records

Every turn writes down what it ran on and what it was given, so a
stored turn can be replayed or kept as training material later.
Nothing here changes what the model is sent or what a client sees.

- **Which model and server.** The reply row carries `model` (and an
  empty `tier` on new rows) from the moment it is created, so a row
  that later fails, is stopped or is interrupted by a restart still
  names its model.
- **What was sent besides the transcript.** The configured system
  prompt, the turn's own system text, the tool definitions and the
  reasoning effort go into one `ChatTurnRequests` row, and the
  reply row's `request_id` points at it. The row is stored once
  per distinct request: a turn whose request equals an earlier one of
  the same person reuses that person's row with the same `digest`.
  The digest is SHA-256 over the JSON object with exactly the keys
  `system_prompt`, `turn_system`, `tools`, `reasoning_effort`, in that
  order (`tools` being the array as sent, `[]` when none); the
  transcript, the model id, the endpoint and the key are not part of
  it, and the endpoint, key and user agent are never stored. There is
  no unique constraint: two rows with one digest (two turns racing) are
  harmless, and readers group by `digest`. `tools_digest` tells rows
  collected under one tool list from rows collected under another. If
  the record cannot be found or written, the plugin logs it and the
  turn runs anyway with `request_id` empty.
- **How the model stopped.** A finished assistant row carries the
  provider's `finish_reason`.
- **How a tool call ended.** A tool row's `outcome` says whether the
  tool succeeded, failed, or the person declined the call; the client
  writes it with the row.
- **The transcript itself** is the ticket's `TicketComments` rows.

System prompts and tool definitions are stored in rows private to the
person, like their messages: `ChatTurnRequests` is
`@personal(user_id)`, and the same text sent by two people is two rows.

## Handlers

- `chat.models {}` — `{ default, models: [{id, label}], vision, voice, voice_message }`: the
  configured default, the `CHAT_MODELS` list offered to clients, plus
  `vision`, the configured `CHAT_VISION_MODELS` ids (never null), plus
  `voice` and `voice_message` (see [Transcription](#transcription)).
- `chat.conversation.create { title?, model?, group_id? }` — files a
  Conversations ticket as the caller.
- `chat.conversation.stop { ticket_id }` — stops the running turn on
  the ticket (body from the last draft, row `stopped`, state back to
  `idle`); answers `{}` when no turn is running.
- `chat.conversation.usage { ticket_id }` — how full the caller's
  conversation is (`context_tokens`, `context_limit`, `compact_at`,
  `compactions`) and what it took: `turn` for the last question and
  `conversation` for all of them, each `{ input_tokens,
  cached_input_tokens, output_tokens, calls, cost_usd }`. `cost_usd` is
  null when a model that answered has no price.
- `chat.conversations.import { group_id? }` and
  `chat.conversations.pending {}` — the conversations import and its
  operator report (see the README's Conversations import section).
- `chat.openai.models`, `chat.openai.completions`,
  `chat.openai.completions.next`, `chat.openai.completions.cancel` —
  the `/v1` handlers (see [The OpenAI handlers](#the-openai-handlers)).
- `transcribe { wav }` — speech to text, registered when the model
  is loaded at start or a download is under way; until the model has
  loaded it refuses with a message that the model is still
  downloading. See [Transcription](#transcription).

At startup the plugin ends every ticket turn row still `streaming`
whose comment the plugin's own user wrote as `error`
(`interrupted by restart`), for turns the previous process orphaned.

## The OpenAI handlers

`chat.openai.models`, `chat.openai.completions`, `chat.openai.completions.next`
and `chat.openai.completions.cancel` serve omni's `/v1` routes. Each seat's
endpoint is treated as a model server: `chat.openai.models` asks every
configured server for `GET <endpoint>/models` (once per distinct endpoint,
cached 60 s) and passes entries through, a label in `CHAT_MODELS` replacing the
entry's `name` and nothing else, filtered to `CHAT_MODELS`
plus the two seat models when `CHAT_MODELS` is non-empty. A server whose
list cannot be read contributes its configured model (and, for the default
server, the `CHAT_MODELS` ids with their labels). `chat.openai.completions`
routes `default` to the default server's model and any other id to the
server that listed it (refreshing once; 404 `model_not_found` when nobody
lists it),
forwarding the client's body with only the model alias, the seat's
`reasoning_effort` (when the request has none and the seat is not
`default`), and streamed `stream_options.include_usage` changed; the session
header carries the `conversation` value or a fresh id. Streamed completions
return a `stream_id` and buffer upstream `data:` payloads as events for
`next` (up to 20 s wait, 60 s idle expiry, `cancel` cancels upstream); a
mid-stream failure ends the stream with one OpenAI error event. Callers
must be humans and within their AI quota (401 / 429). Usage is priced from
the model entry's `cost.text` prices when present, else the seat's ini
prices, and recorded as AI spend. These handlers write no ticket, comment
or turn rows unless the request names a conversation — see
[Saving a conversation](#saving-a-conversation).

## Saving a conversation

When `chat.openai.completions` receives a non-empty `conversation`, it
is the id of a Conversations ticket and the request is saved: the
person's new comments as the caller, the reply comment and its turn row
under the plugin's key in `streaming`, the draft rewritten at most every
300 ms, the final write with body, model, tokens and cost, the ticket's
`idle` → `running` → `idle` moves. The session header still carries the
conversation id.
A request without a `conversation` writes no ticket, comment, turn or
attachment row.

The request carries the whole conversation. The plugin takes its
messages without the `system` ones and matches the saved thread against
the start of that list by role (`user`, `assistant`, `tool`), in thread
order, leaving out rows whose turn ended `error` and stopped rows with
empty text (a stopped row with text counts as an `assistant` row). When
the saved rows are not a prefix of the request's roles it answers 409
`conversation_mismatch` and saves nothing. The messages after the
matched part are new and are saved in order: a `user` message as the
person's comment, written as the caller; a `tool` message as a
tool-result comment with its turn row (`tool_call_id` from the message,
the tool's name from the assistant message that asked for it, the output
cut to the ticket path's 64 KiB cap, outcome always `ok` through this
path). A new `assistant` message after the matched part is refused with
409 `conversation_mismatch`. When the saved rows already end with a
person or tool row and the request is no longer than them, nothing new
is saved and the turn runs (a retry after a failed turn).

Before saving, the caller must be a human who owns the Conversations
ticket and no turn may be running on it: an unreadable or non-Conversations
ticket answers 404 `conversation_not_found` with no upstream call, and a
running or streaming turn answers 409 `conversation_busy`.

A `user` message's `image_url` part whose URL is `omni-file:<file id>`
names a file already stored in omni: it is recorded as that comment's
attachment (`TicketAttachments`, kind `screenshot`), read as the caller,
and sent upstream as a `data:` URI. At most 8 images per message; a
model that takes no images or a file that cannot be read yields the
one-line notes (`[image <id> not sent: model <model> does not take
images]`, `[image <id> not sent: more than 8 images]`, `[image <id>
could not be read]`). Whether a model takes images is the model
entry's `modalities.input` or `architecture.input_modalities` when the
server reported one, else `CHAT_VISION_MODELS`. `omni-file:` URLs are
resolved for requests without a conversation too, without saving
anything.

The model gets the thread as it is saved, behind the configured system
prompt and the client's own `system` messages. The client's
`tool_choice` and `reasoning_effort` go with it. A picture sent earlier
in the conversation is sent again from the thread, so a client that
opened a stored conversation need not have its bytes.

A turn that fails after its stream began ends the stream with an `error`
event, so the client stops waiting and can say why.

### Long conversations

A model answers worse, and costs more, the longer a conversation gets,
and refuses one that is over its window. `CHAT_MAX_CONTEXT_TOKENS`
bounds it; without it nothing does. From three quarters of the limit on, the next question first
has the model write notes of the conversation so far, which replace the
messages they cover in what is sent from then on. The notes are the
ticket's `summary`, the thread itself keeps every message, and a
`system` row says where it was done. When writing the notes fails, the
question is answered from the whole conversation. A client reads how
near the limit a conversation is with `chat.conversation.usage`.

Disconnect versus stop: for a stream that named a conversation,
`chat.openai.completions.cancel` and the 60 second idle rule end only
the stream — the upstream call runs to its end and the reply is saved.
`chat.conversation.stop` (`{"ticket_id"}`, reply `{}`) stops the
running turn on a conversation the caller owns: body from the last
draft, row `stopped`, state back to `idle`; with no turn running it
answers `{}`. A stream that
named no conversation keeps the Epic 1203 behaviour (cancel and idle
cancel the upstream call).

## Two model servers

The plugin holds two model servers, each with its own endpoint, model,
session header, API key and input, cached-input and output prices; the
user agent, system prompt and turn timeout are shared.

- The **default server** serves ordinary chat, a small, fast model. On
  a developer machine that may be a local model server with an
  OpenAI-compatible endpoint and no key. Its configured model is the
  model `default` means and the first one listed.
- The optional **second server** serves its own models. It is
  configured only when both `CHAT_STRONG_ENDPOINT` and
  `CHAT_STRONG_MODEL` are set. Both empty is not a fault — the
  deployment has only the default server, and production installs
  leave it so. One without the other registers the plugin as
  needs-configuration with a message naming the missing key. Its
  configured model is the fallback offered only when that server's
  model list cannot be read.

## Images

`CHAT_VISION_MODELS` is the comma-separated list of model ids that take
images: an id may be the default server's model, the second server's
model or any offered model. `chat.models` reports it as `vision`.

A `user` message's `image/*` attachments are read as the caller
(`plugin.AsCaller`), so a file id the person who sent the turn cannot
read is not read for them, and sent to the model as OpenAI `image_url`
parts (at most 8 per message). Attachments with any other MIME type
are ignored: the client puts a text file's content in the message text
itself. Images are sent on user messages only, never on assistant,
tool or system messages. Every image problem becomes a note appended
to that message's text on its own line, and the turn still starts:

- `[image <name> not sent: model <model> does not take images]`
- `[image <name> not sent: more than 8 images]`
- `[image <name> could not be read]`

## Cached tokens and pricing

A large model is only affordable with prompt caching. The request is
already cache-friendly — a stable session header and an append-only
transcript — and the plugin sends no provider-specific cache markers.
The provider reads `usage.prompt_tokens_details.cached_tokens` (the
OpenAI shape; zero when the detail object is absent) into
`cached_input_tokens`; `input_tokens` stays the whole prompt count. A
turn costs, at its seat's prices:

```
(input - cached) × input price + cached × cached-input price + output × output price
```

A zero cached-input price charges cached tokens at the input price, so
an install that sets none records what it recorded before cached tokens
were counted. A cached count above the input count is clamped to it.
Zero input and output prices record no spend.

## Spend

A finished turn with a non-zero priced cost writes one `AiCalls` row
(`user_id`, the server-vouched billing `group_id`), the same unit and
mutation the [search plugin](../search/search.md) uses.

## Configuration

From `configs/chat-plugin.ini` (`/etc/omni/chat-plugin.ini` in
production), hints in the search plugin's style; the secrets
`CHAT_API_KEY` and `CHAT_STRONG_API_KEY` come from the secrets file,
never the ini. Both keys are optional: a seat with an empty key sends
no `Authorization` header.

| Key | Meaning |
|---|---|
| `CHAT_PROVIDER` | model backend; only `openai` today |
| `CHAT_ENDPOINT` | default seat's OpenAI-compatible base URL (default `https://opencode.ai/inference/go/openai/v1`) |
| `CHAT_MODEL` | default model id |
| `CHAT_MODELS` | `id=label` list offered to clients |
| `CHAT_VISION_MODELS` | comma-separated model ids that take images; an image sent to a model not listed is replaced by a one-line note |
| `CHAT_USER_AGENT` | User-Agent on model requests (default `omni-chat-plugin/<version>`) |
| `CHAT_SESSION_HEADER` | default seat's header carrying the session id (empty sends none) |
| `CHAT_SYSTEM_PROMPT` | system prompt prepended to every turn |
| `CHAT_INPUT_PRICE_PER_MILLION`, `CHAT_OUTPUT_PRICE_PER_MILLION` | default seat's USD per million tokens; both zero records no spend |
| `CHAT_CACHED_INPUT_PRICE_PER_MILLION` | default seat's USD per million cached prompt tokens; zero uses the input price |
| `CHAT_REASONING_EFFORT` | default seat's `reasoning_effort`: `default` (shipped; sends no field) \| `none` \| `low` \| `medium` \| `high` |
| `CHAT_STRONG_REASONING_EFFORT` | second server's `reasoning_effort`, same values |
| `CHAT_STRONG_ENDPOINT`, `CHAT_STRONG_MODEL` | the second server; both empty (shipped) means only the default server. `CHAT_STRONG_MODEL` is the second server's fallback model, offered only when that server's model list cannot be read |
| `CHAT_STRONG_SESSION_HEADER` | second server's session header (default `x-opencode-session`) |
| `CHAT_STRONG_INPUT_PRICE_PER_MILLION`, `CHAT_STRONG_CACHED_INPUT_PRICE_PER_MILLION`, `CHAT_STRONG_OUTPUT_PRICE_PER_MILLION` | second server's prices, same rules |
| `CHAT_TURN_TIMEOUT_SECS` | one turn's bound (default 600) |
| `CHAT_MAX_CONTEXT_TOKENS` | how long a saved conversation may get before its older messages are summarised (at least 16000; default 0 = never) |
| `CHAT_API_KEY`, `CHAT_STRONG_API_KEY` | per-seat keys (secrets file only; optional) |

A cleared endpoint or model, or a half-set second server, registers the
plugin as needs-configuration instead of pretending to work. An empty
key is not a fault. So is a reasoning effort outside the five values;
the message names the key and lists them.

The reasoning effort is fixed per seat by configuration; a client
cannot set it per turn. With `default` the request body carries no
`reasoning_effort` field. Any other value is sent as that top-level
string on every turn of the seat. A server that does not know the field
may refuse the request, so leave it at `default` unless the server
documents it. Changing it needs a plugin restart.

### Running a seat on a local model server

For an operator who has ollama and wants the default seat on it. Every
figure below was measured on 2026-11-21 with ollama 0.40.17 on a 16 GB
card.

- **Endpoint and key.** `CHAT_ENDPOINT` is the server's
  OpenAI-compatible base URL (for ollama, `http://localhost:11434/v1`).
  The seat needs no key, and `CHAT_SESSION_HEADER` can be left empty.
- **The context window is the server's, not the plugin's.** The
  OpenAI-compatible route cannot set a context length per request. The
  server loads a model at its own default, and a request that needs a
  different context length makes it unload and load the model again. On
  the owner's machine a reload took between 100 and 230 seconds, and one
  request waited five minutes and failed. The fix is on the server side:
  give the seat a model name whose context length is fixed in the model
  itself (for ollama, a derived model made from a Modelfile with
  `FROM <model>` and `PARAMETER num_ctx <n>`), and name that model in
  `CHAT_MODEL`.
- **A first turn after the model was unloaded waits for the load.**
  ollama unloads an idle model after its keep-alive time. Loading from a
  spinning disk took 100 to 230 seconds for an 8 GB model; ollama's own
  load timeout is five minutes by default. Either keep the model loaded
  (the server's keep-alive setting) or keep the model files on a fast
  disk. The plugin's turn timeout (`CHAT_TURN_TIMEOUT_SECS`, 600 by
  default) must stay longer than a cold load.
- **A desktop-app server is not a service.** ollama started by its
  desktop application stops when the application is quit, applies its
  own settings over the machine's (it set the default context length to
  65536 over a machine setting of 16384), and updates and restarts
  itself. For chat that must stay up, run the server as a service with
  its settings written down.
- **Thinking.** `gemma4:12b` thinks before it answers unless the request
  says otherwise. One tool offered, the same request each time, through
  `/v1/chat/completions`:

  | request | time | reasoning text | tool call |
  |---|---|---|---|
  | no `reasoning_effort` field | 1.2 to 1.6 s | 260 to 340 characters | correct |
  | `"reasoning_effort": "none"` | 0.4 s | none | correct |
  | `"reasoning_effort": "low"` or `"high"` | 1.1 to 1.4 s | 260 to 340 characters | correct |

  `CHAT_REASONING_EFFORT = none` is what made a simple turn three times
  faster.
- **Size and speed**, to judge a model before trying it: `gemma4:12b`
  (4-bit) used 8.9 GB of the card at a 16,384 context and 9.6 GB at
  65,536, and generated about 100 tokens a second on code and tool calls
  and about 75 on prose.

### Worked configuration: a local default server, an OpenCode Go second server

In the ini (`configs/chat-plugin.local.ini` in dev,
`/etc/omni/chat-plugin.ini` in production); angle brackets are
placeholders:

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

In the secrets file only:

```ini
CHAT_STRONG_API_KEY = <opencode-go-key>
```

The local default seat needs no `CHAT_API_KEY`.

The model backend is generic: one OpenAI-style chat-completions wire
shape (`stream: true`, bearer key when set, user agent, session header) behind
a small provider interface. OpenCode Go's API is the default;
OpenRouter and Gemini's compatible endpoint are config swaps.

## Transcription

Why it lives here: owner decision, 2026-12-12 — speech-to-text has
exactly one consumer, the chat. A separate plugin has costs (a second
unit, package, user, config file and compose service), and they are not
yet shown to be worth paying. So the two start together and are split
again only when a second consumer or separate scaling earns it.

- `transcribe { wav }` — `wav` is the base64 of one WAV; the reply is
  `{ text, seconds, model, words }`: the verbatim transcript, the
  audio's length in seconds, the model that heard it, and the words
  with the times they were spoken (below). Reached as
  `POST /plugin/transcribe` (the route is keyed by handler name) and
  granted by `invoke transcribe` in `[chat_user]`. The name keeps no
  `chat.` prefix, an exception to the `<name>.<verb>` rule in
  [Plugins](../../plugins.md) "Design rules", so clients' URL did not
  change when the handler moved here; the grant names it explicitly.
- Inline audio only. A request with no `wav` is refused with
  `wav is required`; a request that carries `file_id` is refused with
  `inline audio only` (the stored-recording path is gone). The inline
  cap is 8 MiB (~four minutes at 32 kB/s): far above any utterance, and
  low enough that the handler cannot become a way to push a long
  recording through the server; over it the request is refused.

**Words and their times.** Every reply carries `words`: an array —
always present, `[]` when nothing was heard, never `null` — of
`{ text, start_ms, end_ms }` objects, and nothing else changes:
`text`, `seconds` and `model` are as before. A word starts at a
decoder token whose piece begins with `▁` (the sentencepiece word
marker) and continues through the tokens that follow it, so the
words' texts, in order, are `strings.Fields` of `text`; a word's
`start_ms` is never after its `end_ms`, and start times never
decrease from one word to the next. Silence gives an empty `text` and
no words.

The timing rule: one encoder frame lasts the audio's length divided by
the encoder frame count of that run — computed per run from the audio
and the encoder's output, so the encoder's subsampling factor is
whatever the encoder produced and never a hard-coded constant. A
word's `start_ms` is its first token's frame times that; its `end_ms`
is its last token's frame plus that token's duration (at least one
frame — a duration-0 token still covers the frame it was emitted at)
times that, clamped to the audio's length. Both are whole milliseconds
from the start of the audio.

**The audio contract.** 16 kHz mono signed 16-bit PCM in a WAV
container, nothing else. The plugin does not resample: the client that
captured the audio converts it, since resampling here would move three
times the bytes to do work the recorder could do for free. Worse, an
ASR model does not reject mis-declared audio — it transcribes it as
noise — so a WAV whose header lies about its rate would come back a
confident wrong transcript. Rejecting at the door turns that into an
error naming the field that differs. The chunk walk still tolerates the
`fmt ` variants the RIFF spec allows.

**The model.** NVIDIA's Parakeet TDT (the int8 export of
`parakeet-tdt-0.6b-v3`), distributed under CC-BY-4.0. The pinned model
is downloaded from its release (`Codega-dev/omni-models`) and verified
against the pinned checksums in `internal/voicemodel`; adopt a new
version by publishing a new release and changing the manifest, never by
changing a published release. It runs in-process on the CPU through
ONNX Runtime — no network call and no second service. Measured on a
Ryzen 3900X: 7.7 s of speech in 868 ms (real-time factor 0.11); loading
the model costs ~5 s once at startup.

**Concurrency.** Inference runs through a slot semaphore of
`CHAT_VOICE_CONCURRENCY` (default 1): ONNX Runtime already spreads one
inference across cores, so overlapping two does not raise throughput —
it doubles everyone's latency.

**Configuration.** Three keys in the chat ini:

- `CHAT_VOICE_MODEL_DIR` — the directory of a model you supply
  yourself: encoder, decoder and joiner graphs plus `tokens.txt`
  (each graph with or without the `.int8` suffix).
- `CHAT_VOICE_DOWNLOAD` (default false) — download the pinned model
  into the plugin's state directory when no model directory is set;
  about 670 MB once.
- `CHAT_VOICE_CONCURRENCY` — simultaneous transcriptions (default 1).
- `ORT_LIB_PATH` — the ONNX Runtime library when it is not in a
  standard place (empty by default; the unit sets `LD_LIBRARY_PATH` to
  `/usr/lib/omni-chat`, where the RPM installs it).

**A server with no internet access.** Copy the four files
(`encoder.int8.onnx`, `decoder.int8.onnx`, `joiner.int8.onnx`,
`tokens.txt`) from the release above onto the server by hand, check them
against the checksums in `internal/voicemodel`, and set
`CHAT_VOICE_MODEL_DIR` to their directory. A supplied model is loaded
as-is and never downloaded, whatever `CHAT_VOICE_DOWNLOAD` says.

Voice is optional and never takes chat down. With no model source chat
registers and serves turns as usual and the reason is logged once at
start; a failed download is logged once per attempt and retried with a
growing delay (about a minute up to about an hour) while chat serves. `transcribe` is registered when
the model is loaded at start or a download is under way; until the
model has loaded it refuses with a message that the model is still
downloading. A chat configuration fault still registers the plugin
unconfigured, which removes `transcribe` too.

**`chat.models` says whether voice works.** Every reply carries
`voice` (bool: true exactly when the model is loaded) and
`voice_message` (string: empty when `voice` is true, otherwise the
reason: off (naming `CHAT_VOICE_DOWNLOAD`), downloading with the
percentage done, or the last error and that it will be retried).
A client shows its microphone only when `voice` is true.

## Permissions manifest

What this plugin may touch is declared in
[`plugins/chat/permissions.txt`](../../../../plugins/chat/permissions.txt):
the fragment's approval grants the plugin its own tables, and the
manifest states the spend side (`write aicalls`) so the static check
sees it. The [`roles.txt`](../../../../plugins/chat/roles.txt)
template `[chat_user]` carries `invoke chat.models`,
`invoke chat.conversation.create`, `invoke chat.conversation.stop`,
`invoke chat.conversations.import`, the `chat.openai.*` handlers,
`invoke transcribe`, read, write, delete and subscribe on
`chatsessions` and `chatmessages` (kept for the import), and
`read workflowstates`, by which a client lists the person's conversations.

## Operator steps

1. Approve the fragment: `POST /schema/apply` with the plugin name as
   the fragment, until the plugin stops reporting `needs-schema`.
2. Approve the `write aicalls` manifest through the filed
   AccessRequests ticket (`needs-permissions` until then).
3. Enable the module for each group (`POST /plugins/enable`), which
   instantiates `[chat_user]`.
4. Provision the keys the seats need (`CHAT_API_KEY`,
   `CHAT_STRONG_API_KEY`) in the plugin's secrets file; a seat on a
   local model server needs none. A fragment change (such as the
   nullable `cached_input_tokens` column, or the five nullable
   `ChatMessages` columns and the `ChatTurnRequests` table of
   [What a turn records](#what-a-turn-records)) is approved again in
   step 1; a restart alone does not load it.

## See also

- [Plugins](../../plugins.md) — the plugin model, auth, and the request envelope.
- [Permissions & scoping](../../permissions-and-scoping.md) — the `@personal` boundary the reply relies on.
- [Subscriptions & events](../../subscriptions-and-events.md) — the row and stream-delta events the client refetches on.
- [search](../search/search.md) — the quota check and spend pattern this plugin copies.
- [git](../git/git.md) — the same envelope-identity discipline, for commit authorship.

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/chat"}
filter: {"component": {"_in": ["plugins", "plugins/chat"]}}
```
