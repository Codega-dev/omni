# plugins / ears

Part of [plugin context pages](../index.md). The plugin turns one WAV into
one verbatim transcript: NVIDIA's Parakeet TDT model running in-process on
the CPU through ONNX Runtime — the same shape as search's ONNX
embedder, and for the same reason: a resident model with no second
service to keep in step. It registers a single reverse-RPC handler
(`ModeLoadBalance` — transcription is stateless, so replicas are
interchangeable) and owns no tables, no tickets, and no workflow.

That narrowness is deliberate. Transcription is a *capability*, not a
domain: the caller who asked for it already knows what the words are
for. The plugin holds no ticket semantics — what a transcript *means*
is the caller's business — which keeps it out of the Task pipeline
entirely: mci's shepherd stays the sole owner of a voice ticket's
progress, and a second consumer of its "open" state would have raced
it.

## Handlers

- `transcribe { file_id }` — fetch the recording from the file store
  and transcribe it. The bytes travel blob-store-to-plugin, never
  through the server. Answers `{ text, seconds, model }`.
- `transcribe { wav }` — base64 inline audio for short clips that were
  never uploaded. Exactly one of `file_id` and `wav` must be set;
  sending both is an error rather than a silent preference, so a
  caller mixing a stale clip with a fresh id fails loudly.

The two shapes exist because the two callers hold different things. A
voice task already uploaded its recording as durable evidence on the
ticket, so it sends an id. A chat utterance was never uploaded and has
no reason to be — at a few hundred kilobytes, inline is cheaper than a
store round trip plus the orphaned blob it would leave behind. The
inline path caps at 8 MiB (~four minutes at 32 kB/s): far above any
chat utterance, and low enough that it cannot become a way to push a
long recording through the server by accident. Over the cap, the error
names the other path — a recording that large is worth storing anyway.

## The audio contract

16 kHz mono signed 16-bit PCM in a WAV container, nothing else. The
plugin does not resample: the client that captured the audio converts
it, since resampling here would move three times the bytes to do work
the recorder could do for free. Worse, an ASR model does not reject
mis-declared audio — it transcribes it as noise — so a WAV whose
header lies about its rate would come back a confident wrong
transcript with nothing to trace it to. Rejecting at the door turns
that into an error naming the field that differs. Strict about the
*format* is not strict about the *container*: the chunk walk tolerates
the `fmt ` variants the RIFF spec allows (an 18-byte `fmt ` with
cbSize once got a good recording rejected, and that strictness bought
nothing).

## Concurrency and fetching

Inference runs through a slot semaphore (default 1): ONNX Runtime
already spreads one inference across cores, so overlapping two does
not raise throughput — it doubles everyone's latency. Scale out with a
second replica, not more in-process concurrency. Stored recordings
download via a fresh presigned URL per attempt (a retry can never
replay an expired signature), up to three attempts; the fetch is
capped (default 128 MiB, ~70 minutes) so a hostile or corrupt row
cannot make the process allocate unboundedly. The plugin's own
identity authorises the download — the caller's identity got it as far
as the handler, and the presign is the second, independent check on
the bytes themselves.

## Configuration

`EARS_MODEL_DIR` (required — encoder, decoder, joiner graphs plus
`tokens.txt`; missing registers `needs-configuration`, never a
crash-loop and never a silent fake), `ORT_LIB_PATH` (ONNX Runtime when
not in a standard place), `EARS_MAX_FILE_BYTES`, `EARS_CONCURRENCY`.
Measured on a Ryzen 3900X: 7.7 s of speech in 868 ms (real-time
factor 0.11); loading the model costs ~5 s once at startup.

## Permissions manifest

What this plugin may touch is declared in
[`plugins/ears/permissions.txt`](../../../../plugins/ears/permissions.txt):
one `<action> <resource>` grant per line, announced at registration and recorded as `declared_permissions`, materialised when an operator approves the AccessRequests ticket the server files (see [Plugins](../../plugins.md) (Permissions)).

## See also

- [Plugins](../../plugins.md) — the plugin model, auth, and the request envelope.
- [Files & storage](../../files-and-storage.md) — the store recordings download through.
- [Tickets](../../tickets.md) — voice tickets, whose progress the caller owns.

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/ears"}
filter: {"component": {"_in": ["plugins", "plugins/ears"]}}
```
