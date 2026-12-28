# Files & storage

omni stores files without ever touching their bytes. A `file` table block declares
that a table holds uploads; the engine generates an upload flow, a download flow,
and the metadata row that ties them together — but the bytes themselves travel
**directly between the client and the storage backend**, signed for by the server
and never streamed through it.

This is the same bet as everywhere else in omni. The server's job is metadata, auth,
and presigning. It is not a file proxy, and refusing to become one is what keeps a
single small binary able to back terabytes of uploads.

---

## The `file` block

A `file` block is a table kind, declared like any other table but with file
directives. The shipped example (`schema/Files.dsl`):

```
file Files {
  id           uuid        pk  default(gen_random_uuid())
  group_id     uuid        ->Groups.id
  folder       text        ?                    "logical folder path; null = root"
  filename     text
  mime_type    text
  size_bytes   int
  content_hash text        ?
  storage_key  text        hidden
  confirmed_at timestamptz ?
  uploaded_at  timestamptz default(now())

  @storage(backblaze, bucket=garnish, region=us-east-005, prefix=garnish)
  @maxsize(50mb)
  @scoped
}
```

A deployment can replace the bucket and region of every `backblaze` directive
with the `B2_BUCKET` and `B2_REGION` keys in `omni.ini` (`omni deploy` sets them
from the Backblaze key); blank keeps the schema's values, and a dev checkout
ships them blank.

The metadata columns (`filename`, `mime_type`, `size_bytes`, `storage_key`,
`confirmed_at`, `uploaded_at`) are the engine's contract; you add whatever else the
row needs (`group_id`, `folder`, FKs). `storage_key` is `hidden` — it never appears
in GraphQL output, because it is the server's internal pointer into the backend.

For each `file` block the engine emits four GraphQL fields (`internal/engine/files.go`):

| Field | Kind | Purpose |
|---|---|---|
| `requestUpload<Name>(input, expiresIn)` | mutation | reserve a row, get a presigned upload URL |
| `requestUpdate<Name>(id, input, expiresIn)` | mutation | reserve a new version row superseding `id`, get a presigned upload URL |
| `confirmUpload<Name>(id)` | mutation | verify the bytes landed, mark the row confirmed |
| `<name>DownloadURL(id, expiresIn)` | query | get a presigned download URL |

A presigned URL works for whoever holds it, signed in or not, until it expires.
`expiresIn` is that time in seconds, 1 to 3600; without it a URL works for an hour.
Ask for less when the URL is handed on, as the
[wiki plugin](plugins/wiki/wiki.md#images-without-a-grant-on-files) does. It can only
shorten: more than an hour is refused.

A file table's `delete<Name>(id, purge)` deletes the row and, with `purge: true`, the
stored bytes first; if they cannot be deleted the row stays and the call fails.
Without `purge` the bytes stay in the backend.

There are two kinds of backend deletion. Plain `Delete` hides the object: on a
versioned bucket (Backblaze buckets are versioned) it writes a delete marker,
so the object is invisible but its bytes stay stored and billed until bucket
lifecycle rules reclaim them — that hidden copy is the recovery window for a
replaced file. `DeletePermanently` removes every stored version of the object,
delete markers included, by listing the object's versions and deleting each by
its version id, so the bytes are gone. It is an optional backend capability
(`storage.PermanentDeleter`); the `storage.DeletePermanently` helper uses it
when present and falls back to plain `Delete` otherwise. It requires the
application key to list and delete file versions (`s3:ListObjectVersions` and
deleting by version id); a key that can only hide objects cannot purge them.
Deleting permanently is idempotent in effect — an object with no versions is
success, and retrying after a partial failure finishes the job.

(For `Files`: `requestUploadFiles`, `requestUpdateFiles`, `confirmUploadFiles`, `filesDownloadURL`.)

### File directives

| Directive | Effect |
|---|---|
| `@storage(adapter, key=val, ...)` | which storage backend(s) back this block (repeatable for multi-storage) |
| `@maxsize(50mb)` | upper bound on upload size; enforced *and* signed into the presigned URL |
| `@mimetypes(image/png, image/*, ...)` | allowed Content-Types; `type/*` wildcards match a whole family |

`@maxsize` and `@mimetypes` are checked by the engine at `requestUpload` time **and**
baked into the presigned URL where the adapter can express them — so the storage
backend rejects a non-conforming PUT at the door, before the bytes (and the bill)
land. The server can't be the only enforcement layer, because it never sees the
upload; this is a storage-package invariant.

---

## The upload flow

Three steps, and the server never sees a byte:

```
                   1. requestUploadFiles(input)
   client ───────────────────────────────────────▶ omni
          ◀─────────────────────────────────────── { id, presignedURL, method, headers, expiresAt }

                   2. PUT/POST raw bytes
   client ═══════════════════════════════════════▶ storage backend (B2/S3/…)

                   3. confirmUploadFiles(id)
   client ───────────────────────────────────────▶ omni  (Stat verifies size)
          ◀─────────────────────────────────────── the confirmed Files row
```

**1 — `requestUploadFiles`.** The resolver validates `mimeType` against
`@mimetypes` and `sizeBytes` against `@maxsize`, generates a `storage_key`, inserts
the metadata row with `confirmed_at = NULL`, and mints a presigned URL (**1 hour**,
or `expiresIn`). It returns an `UploadResponse`:

```graphql
type UploadResponse {
  id:           ID!
  presignedURL: String!
  method:       String!      # "PUT" (S3-style), "POST" (Cloudinary), or "PICKER" (reference adapters)
  headers:      [UploadHeader!]!   # headers the client must send on the PUT
  formParams:   [UploadHeader!]!   # POST body fields / picker config; empty for plain PUT
  expiresAt:    DateTime!
}
```

**2 — direct transfer.** The client uses `presignedURL` + `method` + `headers`
to send the bytes straight to the backend. omni is not in this path.

**3 — `confirmUploadFiles`.** For byte-storage adapters the resolver calls `Stat`
on the backend, asserts the uploaded size matches the `size_bytes` the client
reserved, sets `confirmed_at = now()`, and fires the file event on the eventbus.
Confirm is **idempotent** — an already-confirmed row is returned unchanged. An
unconfirmed row whose bytes never arrived is an orphan the backend's `Delete` path
(and the orphan GC) can reclaim.

### Empty and reference uploads

`sizeBytes` of `0` is accepted — a freshly created empty document is a legitimate
upload. Only a negative size is rejected. Reference adapters (below) accept `0`
because the client may not know a picked file's size in advance.

---

## The download flow

```graphql
query { filesDownloadURL(id: "…") }   # → a short-TTL presigned GET URL
```

`<name>DownloadURL(id)` checks the caller's `read` permission on the table
and resolves the row through the same permission and scope path as the
table's by-id read: the caller must hold `read` on the table and the row
must be in their group scope. A row the caller may not read, and an id
that does not exist, both answer the same "not found" — the field never
confirms that an id exists. It then picks the right adapter from the
stored `kind` and returns a presigned **GET** URL (1 hour, or `expiresIn`). The client
GETs it directly from the backend. Again, no bytes through the server.

Bytes never transiting omni is the load-bearing property of this whole subsystem:
it is what lets one process front unlimited storage, and what keeps file traffic off
the rate limiter's query-time budget.

---

## Storage adapters

A storage backend is an adapter implementing `storage.Storage`
(`internal/storage/storage.go`) — four methods, all about pointers and metadata,
never streams:

```go
type Storage interface {
    PresignedUpload(ctx, key string, opt UploadOptions) (PresignedURL, error)
    PresignedDownload(ctx, key string, ttl time.Duration) (PresignedURL, error)
    Stat(ctx, key string) (size int64, etag string, err error)   // confirmUpload check
    Delete(ctx, key string) error                                // row delete + orphan GC
}
```

Adapters register themselves by name in `init()` (`storage.Register`); the engine
opens one per `@storage` directive via `storage.Open(adapter, config)`. Adapters
receive their credentials from the **secrets file** (loaded once at startup, handed
to `storage.Open` as a `storage.Credentials` map), never from the process
environment or the DSL `@storage` config — so credentials never live in the schema. A misconfigured adapter fails server
startup loudly rather than at first upload.

### Shipped adapters

| Adapter | `@storage` name | Notes |
|---|---|---|
| Backblaze B2 | `backblaze` | the production default; B2 over the S3-compatible API, presigned PUT |
| Amazon S3 | `s3` | S3-style presigned PUT; signs `Content-Length` to the reserved exact size |
| Local disk | `local` | **dev only**; HMAC-signed URLs served by a small in-process handler, which refuses more bytes than were declared and lets no stored file run script on omni's origin |
| Cloudinary | `cloudinary` | POST-based upload; the policy goes in `formParams`, `method = "POST"` |
| Google Drive (bytes) | `drive` with `mode=bytes` | **byte-storage**: omni owns the files in one SA-owned folder via the Drive v3 API; uploads via resumable sessions, downloads federated through omni (see below) |
| Google Drive (reference) | `drive` (default) | **reference** adapter (picker flow; omni holds only the file ID) |
| OneDrive | `onedrive` | **reference** adapter |
| Dropbox | `dropbox` | **reference** adapter |

**Byte-storage adapters** (Backblaze, S3, Cloudinary, local, Drive in
`mode=bytes`) control the bytes: the client uploads to them and the
server `Stat`s them to confirm.

**Reference adapters** (Drive, OneDrive, Dropbox) do *not* hold the bytes. The
client opens the provider's native **file picker** with its own OAuth session,
picks a file, and registers the provider's file ID or share URL as the
`storage_key`. `requestUpload` returns `method = "PICKER"` with picker config in
`formParams`; `confirmUpload` skips size verification (the server never controls the
bytes). An adapter signals this by implementing `storage.ReferenceStorage`
(`IsReference() bool`); the engine branches on it
(`isReferenceStorage` in `internal/engine/files.go`).

The local adapter is the only one that serves bytes from disk; it
verifies its own HMAC signatures, so it sits outside the auth middleware.
The Drive byte-mode adapter also registers a handler — but it spends the
server-held service-account token, so it mounts **behind** omni auth like
`/query` (federation: one omni identity in, backend credential applied
server-side). Its downloads transit omni, unlike B2 presigned GETs; its
uploads stay direct via resumable session URIs. Every other remote
adapter contributes no routes — their bytes go straight between client
and provider.

### Multi-storage blocks and the picker

A `file` block may declare more than one `@storage` directive. Then `requestUpload`'s
`input.kind` selects the adapter (required when there's more than one; ignored when
there's exactly one), and the chosen `kind` is written to the row so `confirm` and
`download` resolve to the same backend. `pickStorage` (`internal/engine/files.go`)
does the selection and returns a helpful error listing the valid kinds.

### Versions with `requestUpdate`

Confirmed rows are immutable — an update mints a **new row** superseding
the old one, never rewrites bytes under a live id:

```
mutation { requestUpdateFiles(id: "<v1 id>", input: { ... }) { id presignedURL ... } }
# → PUT new bytes → mutation { confirmUploadFiles(id: "<v2 id>") { ... } }
```

* The child inherits identity and location (filename, folder, group and
  other FKs) from the parent; the input supplies only the new content
  descriptors (`mimeType`, `sizeBytes`, `externalKey`). Updates stay on
  the parent's backend — there is no cross-backend move.
* The linkage is explicit: the parser injects a nullable, filterable
  `supersedes_id uuid ? ->Self.id` column into every `file` block, and
  the child writes the parent id there. A row is *superseded* iff another
  row points at it; the current version is the latest confirmed,
  non-superseded row at a path.
* Confirming the child **deletes the parent's object immediately**
  (delete-on-supersede). The parent *row* stays for history and stable
  old links; backend lifecycle rules are the recovery window. The
  orphan GC is uninvolved — it never touches confirmed rows.
* Quota discipline: the engine writes no `StorageDelta` rows. Whoever
  calls update writes `+size` at child confirm and `−size` for the
  retired parent object (see [Quotas & rate limits](quotas-and-rate-limits.md)).
* Deleting a confirmed row via generic `delete<Name>` drops the row and
  leaves the backend object, unless the call says `purge: true`.

### Backends that assign their own IDs

Most adapters sign the engine-minted key — but Drive assigns file IDs at
creation, before the row exists. Such adapters implement
`storage.KeyMinter`: the engine calls `MintKey` (create empty object +
open upload session) instead of `PresignedUpload`, and the returned
canonical key replaces the fallback everywhere downstream. If the row
insert then fails, the engine retires the minted object best-effort.

---

## The durable `/files/<folder>/<name>` route

`<name>DownloadURL(id)` is keyed by **row id**, which is fine for an app holding live
references but useless for a link you want to embed in a document: re-uploading a
file mints a new row id and breaks the link.

`GET /files/<folder>/<name>` (`cmd/omni/filesroute.go`) solves that. It is a
**path-addressed, durable** download link — addressed by the file's
folder-name path and filename, which stay stable across re-uploads — that
**302-redirects** to a freshly presigned GET URL. With versions, it
resolves to the **current** row: confirmed only, non-superseded, latest
`uploaded_at`. Unconfirmed rows (bytes never arrived) are never served.

### It cannot bypass permissions

This is the part to understand. The route resolves a path to a file **only through
the same `@scoped` `files` query a client would run at `/query`**, executed with the
request's own authenticated context:

1. The route is mounted **behind the same auth chain as `/query`**
   (`cmd/omni/main.go`) — observability, authentication, rate limiting.
2. To turn `<folder>/<name>` into a row id, it runs the engine's own `files` GraphQL
   query (`resolveScopedFileID`) with the caller's context. Group scoping
   (`BeforeList` / `AfterRead`) and any future ACL filters apply **unchanged** — it
   sees exactly the files that caller would see at `/query`. It never reads storage,
   never calls `GetByID`, and never trusts a client-supplied id.
3. An unauthenticated request has no group scope and resolves nothing.
4. A path the caller can't see and a path that doesn't exist both return **404** —
   the route never confirms a file's existence to someone not scoped to it.

Once a scoped id is in hand, the route calls the same `filesDownloadURL` resolver and
302-redirects to the presigned URL. The resolver re-checks the caller's `read`
permission and group scope on that id (defence in depth — the scoped query
above already vetted it), so even a hand-supplied id the caller can't see
answers "not found". The redirect carries `Cache-Control: private,
no-store` so the browser re-resolves through the route every time (the presigned URL
is short-lived; the path link is forever). Net effect: a stable, embeddable URL that
grants **no access `/query` wouldn't already grant**.

---

## Working examples

### Upload (three round trips)

```graphql
# 1. Reserve a row + get a presigned PUT URL.
mutation {
  requestUploadFiles(input: {
    filename: "report.pdf"
    mimeType: "application/pdf"
    sizeBytes: 184320
    groupId:  "1f2e…"
  }) {
    id
    presignedURL
    method        # "PUT"
    headers { name value }
    expiresAt
  }
}
```

```bash
# 2. Send the bytes straight to the backend (omni is not in this path).
curl -X PUT "<presignedURL>" \
  -H "Content-Type: application/pdf" \
  --data-binary @report.pdf
```

```graphql
# 3. Confirm — server Stats the object, verifies size, marks it confirmed.
mutation { confirmUploadFiles(id: "<id from step 1>") { id filename confirmedAt } }
```

### Download

```graphql
query { filesDownloadURL(id: "<file id>") }
# → "https://…backend…/…?X-Amz-Signature=…"  (presigned GET, valid ~1h)
```

### Durable path link

```bash
# Behind the same auth as /query; 302s to a fresh presigned GET.
curl -L -H "Authorization: Bearer $OMNI_API_KEY" \
  "https://omni.example.com/files/docs/reports/report.pdf"
# A path the caller isn't scoped to → 404 (indistinguishable from "no such file").
```

## See also

- [Permissions & scoping](permissions-and-scoping.md) — the `@scoped` enforcement
  the `/files/` route rides on.
- [Quotas & rate limits](quotas-and-rate-limits.md) — `StorageDelta` accounting for
  the bytes these flows move.
- [Schema DSL](schema-dsl.md) — the `file` block and its directives in the grammar.
- [Subscriptions & events](subscriptions-and-events.md) — the file event
  `confirmUpload` fires.
