# Web apps

omni serves one web app — the *main app* — at its `/` catch-all, and when
`OMNI_APPS_DOMAIN` is set, one web app per group at its own host
([group apps](#group-apps)). The app is
stored as versions: a client uploads the app's files through the ordinary
[files](files-and-storage.md) flow, and a publish flips a version live in one
transaction. Serving switches the moment the transaction commits, a restart
flips back to the last live version, and until a first publish the `/`
catch-all serves the static `OMNI_WEBAPP_DIR` directory instead.

The bet is the same as everywhere else in omni: the server is metadata, auth,
and presigning — not a build system, and not a permanent file proxy. The
staged bytes of a published version do transit the server once (storage →
server → disk), because serving a static directory from disk is what keeps
the app fast; everything else stays signed and direct.

---

## The tables

`schema/core-apps.dsl` declares three blocks:

- **`WebApps`** — one row per group (`group_id` unique), holding the
  `live_version_id` pointer. Only the root group's row ever carries a live
  version — publishing the main app is a root-group operation — unless
  [group apps](#group-apps) are on, when each group's row may carry its own.
- **`WebAppVersions`** — the versions: a label, who published
  (`created_by`), and `published_at`, stamped when the version goes live.
- **`WebAppFiles`** — a `file` block (`@storage(backblaze, bucket=garnish,
  region=us-east-005, prefix=apps)`, `@maxsize(200mb)`, `@scoped`): the
  version's file set, each row with its path inside the version directory,
  its bucket key, and `confirmed_at` once the upload finished.

All three are `@scoped`: rows anchor at the row's `group_id`, so writes are
checked against the caller's grants reaching that group like every other
scoped table ([permissions](permissions-and-scoping.md)).

Two columns are **server-written** and refused on client writes:
`WebApps.live_version_id` and `WebAppVersions.published_at`. A version goes
live only through the publish route; the trail is the only writer.

---

## Publishing

### Through MCP

An MCP client publishes with two calls and one upload between them:

1. `app_upload` takes the files' paths and sizes (and, optionally, a `group`
   handle and a `label`). It creates the version and returns, per file, a
   presigned `url`, its `method` (`PUT`) and `headers`.
2. The client PUTs each file's bytes to its `url` with those headers.
3. `app_publish` takes the `version_id`, confirms every uploaded file and
   publishes the version through the same code as the route below.

The caller is the person signed in to the MCP session: every row and the
publish run under their grants, and no key or environment variable is
involved. The `group` handle names the target; omitted or empty means the
main app, the root group's. A reply carries presigned addresses, so one
that would exceed `MCP_RESULT_LIMIT` is an error rather than cut. A publish
through MCP records `source = mcp` on the `app.publish` row, with the
client's name in its message; the route records `admin`. See [MCP](mcp.md).

### Through the route and the command line

`POST /apps/publish {"version_id": "<uuid>"}` publishes one version of a
group's app: the main app from the root group, or a [group app](#group-apps)
from any group once `OMNI_APPS_DOMAIN` is set. The refusal order is the contract:

| Status | When |
|---|---|
| `405` | not a POST |
| `401` | no caller |
| `503` | `OMNI_APPS_DIR` unset (publishing disabled) or no file storage wired |
| `400` | missing `version_id` |
| `404` | the version does not exist |
| `403` | the caller lacks `write` on `webapps` reaching the version's group |
| `400` | the version belongs to a group other than the root group and `OMNI_APPS_DOMAIN` is empty — only the main app can be published |
| `400` | an unsafe path (traversal, absolute, backslash, empty), a path claimed by two rows, an unconfirmed upload, or a set with no `index.html` |

From a build machine, use the CLI instead of calling the route by hand:

    OMNI_API_KEY=<key> omni app publish -server https://codega.io -dir web/dist [-group <handle>] [-label <text>]

The key is read from `OMNI_API_KEY` only (never a flag, never printed).
For garnish, publish its built app with `-dir garnish/web/dist`. The command
reads the caller's id from `viewer`, creates a version with `createdBy` set
to that id, uploads every regular file under `-dir` (nested included) by
requesting, PUTting and confirming each file, then calls `POST /apps/publish`
and prints the version id and the reply's `url`.

To roll back, publish a kept version again by its id: `POST /apps/publish`
with the earlier version id makes it live at once, using the copy already
on disk. A version whose files have been deleted is gone for good —
publishing it answers 400 — so rebuild it from git and upload it again.
So a label should name the commit of every repository that went into the
build: it is the only way back to an older build once its files are
deleted.

On success, in order: the version's confirmed files are downloaded out of
the app bucket into a staging directory, each file's bytes checked against
the row's `size_bytes` (a truncated download never goes live), and the
staging directory renamed into `OMNI_APPS_DIR/<version_id>` (the rename is
the atomic flip — a served directory is never half-populated); one
transaction upserts the root
group's `WebApps` row with the new `live_version_id` and stamps
`webappversions.published_at`; the trail records an `app.publish` row
([audit](audit-trail.md)); serving switches; and the reply
`{"version_id", "group_id", "url"}` goes out.

A failed publish leaves the previous version live: the stage is discarded,
the transaction never commits, and serving is untouched.

### Keeping old versions' files

A version's files are its `webappfiles` rows and objects in storage, plus
its staged directory under `OMNI_APPS_DIR/<version_id>`. omni deletes them
for versions that no longer need them, so old builds do not accumulate
forever. A version keeps its files when:

- it is the group's live version;
- it is the previously live one — of the other published versions, the one
  with the newest `published_at`;
- it was published and stopped being live less than 24 hours ago; or
- it was never published and was created less than 24 hours ago.

A group with published versions but no live pointer keeps its two newest
published ones. Everything else is deleted: each storage object is deleted
permanently, its `webappfiles` row goes, and the staged directory is
removed. The `webappversions` row always stays, so the version's history
survives. The 24 hours count from the replacement — the moment a newer
version went live — not from the version's own publish, because that is
when a rollback to it stops being a quick, safe fallback: while a
replacement is fresh, rolling back is likely; a day later it is a
rebuild. (`published_at` is re-stamped on every publish, so a version
that was published again counts from its latest time live.)

Cleanup runs in the background after every successful publish, once after
the boot restore, and every hour; a publish and a cleanup never overlap.
A publish whose staged directory is already complete — every file present
at the size its row says, and no other file — uses that directory and
downloads nothing. Publishing a version whose files were deleted answers
400, saying the app has to be built and uploaded again.

---

## Serving

The `/` catch-all consults the live pointer on every request:

1. **A publish has flipped the pointer** — serve `OMNI_APPS_DIR/<version_id>`.
2. **No live version** — serve the static `OMNI_WEBAPP_DIR` directory (the
   TinyGo-compiled designer shipped with the RPM).
3. **Neither** — `404`.

A restart flips serving back to the live version via a boot restore that
runs in the background and never delays the listeners: the database's live
pointer names the version, and the staged directory usually persists under
`/var/lib/omni/apps` across restarts. A missing directory (fresh host,
wiped disk) is fetched again from storage and staged into place — until
the re-fetch lands, `/` keeps serving the `OMNI_WEBAPP_DIR` fallback, and
a failed re-fetch is logged with the version id and retried on the next
boot.

An app may bring a `404.html`, as for GitHub or GitLab Pages: a browser that goes to an
address the app has no file for gets that page, with status 404 and a CSP of its own. It
can say so in the app's own words, or lead an address of an earlier site to the app's
form of it. Requests for scripts, pictures and data get the plain 404 as before.

The app surface carries the same security headers and CSP as the static
webapp directory: `nosniff`, `no-referrer`, `DENY` framing, and a CSP that
pins the app's API origin.

`connect-src` names the app's own origin, the API origin over `https` and
`wss`, and the exact origin of each `@storage` backend in the served schema
that hands out presigned URLs. These origins are taken from the backend
itself: for example the bucket's virtual-hosted host, the endpoint host with
`path_style`, and `api.cloudinary.com`/`res.cloudinary.com`. There is never
a wildcard. Backends omni serves itself (local, Drive byte mode) and
reference backends add nothing. The policy follows schema reloads without a
restart.

The bucket's CORS rules must allow the site's origin for `GET` and `PUT`
(including the preflight `OPTIONS`); otherwise the browser still refuses
the request.

An app may show pages of other sites in frames, such as a film or a shared
document. It names their sites in its `index.html`, and the CSP lets the
browser frame those and no other:

```html
<meta name="omni-frame-src" content="https://video.example https://*.maps.example">
```

A site is `https://` and a host, whose first label may be `*`; anything else in
the list is left out. Without the tag only the app's own origin can be framed.

Font files (`.ttf`) are served as `font/ttf`. A font whose file name carries
a content hash — it ends in a dot, exactly 12 lowercase hex digits and
`.ttf`, as in `fonts/<name>.<12 hex digits of the sha256>.ttf` — is served
with `Cache-Control: public, max-age=31536000, immutable`, and a `.ttf.br`
precompressed sibling is served when the client accepts `br`, the same as
for `.wasm`. Any other `.ttf` (no hash) gets `Cache-Control: no-cache`, and
a missing font is never answered with the immutable header.

---

## Group apps

When `OMNI_APPS_DOMAIN` is set, every group can publish its own app. The
setting names the domain: a group's app host is `<group handle>.<domain>`,
and the app origin is that host with the scheme and port of
`OAUTH_REDIRECT_BASE`. The group's handle must name a valid DNS label, and
the host must not equal the public origin's host or a host listed in
`OAUTH_ALLOWED_REDIRECTS` — a publish that cannot name the host answers
`400` saying why. The operator needs a wildcard DNS record for
`*.<domain>`; the wildcard certificate omni already issues for the public
domain covers these hosts. Empty (the default) turns group apps off: no
request is routed by host, and `POST /apps/publish` keeps refusing a
non-root group.

Publishing is the same route under the same rule — the caller holds `write`
on `webapps` reaching the version's group — so the publish right is granted
to a group's role exactly like every other scoped write
([permissions](permissions-and-scoping.md)). The first publish creates the
app's OAuth client, named `<group name> app`, whose only redirect address
is the app origin; later publishes keep it. The version's files stage and
flip like the main app's, and the reply's `url` is the app origin plus `/`.

### What the app host serves

The app host answers a fixed list and nothing else. Every other path that
is not one of the app's files answers `404`, and a file in the app named
like one of the fixed routes never stands in for it — the fixed routes are
dispatched first:

| Route | What it is |
|---|---|
| `GET /omni-app.json` | the app's sign-in descriptor |
| `POST /oauth/token` | the token endpoint, answering only for this app's client |
| `POST /query` | GraphQL, with the main host's rate limiting, mounted through `MiddlewareOnly(<app origin>)` |
| `/subscriptions` | the WebSocket endpoint; the connection's authentication accepts only the app origin |
| `/files/…` | durable file downloads, as on the main host |
| everything else | the app's files from its live version directory |

The main host's `/auth/`, `/oauth/authorize`, `/oauth/continue`,
`/oauth/register`, `/oauth/grants`, `/apps/publish`, `/mcp`, `/plugin/`,
`/plugins/`, `/schema/`, `/scim/`, `/v1/`, `/audit/`, `/accessrequests/`,
`/metrics` and `/health/` are the main host's; an app host has none of
them. The API surface refuses an API key, an audience-less session, a
delegated token, an `/mcp` token and another app's token each with `401`.

### The sign-in an app must implement

`GET /omni-app.json` names the whole flow: the app's `client_id`, the
authorize endpoint — sign-in always happens on the main host, the public
origin's `/oauth/authorize` — this app host's `token_url`, the `resource`
the issued token carries (the app origin), and the group's id, name and
handle. The app runs the ordinary authorization-code + PKCE flow against
those, asking for its own origin as the resource: an app client asking for
`/mcp`, or any other client asking for an app origin, is refused with
`invalid_target`, and a redirect address on the main host or under the apps
domain is accepted only for the app client that owns that origin.

The consent page names the app and the limit: "Allow the Accounting app to
act as `<email>` inside Accounting and the groups beneath it? It cannot
see or change anything else." The access token lives one hour and carries
the app origin as its audience; refresh rotates as always, and the grant
appears in the person's `GET /oauth/grants` list under the client's name,
revocable there.

On an https public origin the sign-in cookies — the state cookie and the
two OAuth flow cookies — carry the `__Host-` prefix with `Path=/`, `Secure`
and no `Domain`, and only those names are accepted, so an app host under
the apps domain cannot plant a sign-in cookie for the main host. On http
the names are today's.

### What a group app can and cannot do

The app acts inside its group, not beyond it: a token whose audience is the
app origin resolves to the group's ltree path, and the query surface sees
only the `@scoped` tables of that group and the groups beneath it.
Personal tables, unscoped tables and plugin calls stay refused; opening
any of them is a later decision per table or handler. Every write the app
makes is audited with `source = app` and a message naming the group's
handle ([audit](audit-trail.md)). An app whose group is deleted or loses
its handle answers an error, so its tokens stop working.

Publishing to a group is close to being admin of that group for those who
open it: the app acts as its opener inside the group and the groups beneath
it, the bound group counts as that opener's direct group, and the app's
queries see every `@scoped` table of the scope — nothing outside it.
Whoever holds the publish right shapes what runs on that host for everyone
who opens it, so grant `write` on `webapps` reaching the group only to the
roles that should be able to ship an app for that group.

---

## Configuration

| Name | Meaning | Default |
|---|---|---|
| `OMNI_APPS_DIR` | Where published versions are staged and served from. Empty disables publishing — the route answers `503`. | `/var/lib/omni/apps` (production ini); empty in dev |
| `OMNI_APPS_DOMAIN` | The domain that gives each group's published app its own host, `<group handle>.<domain>`. Empty (the default) turns group apps off — see [Group apps](#group-apps). | unset |
| `OMNI_WEBAPP_DIR` | The static directory served until a version goes live. | unset |

`OMNI_APPS_DIR` lives under `/var/lib/omni`, which the service unit already
grants `omni-app` write access to — no extra packaging is needed for
publishing to work.

---

## See also

- [Files & storage](files-and-storage.md) — the upload flow `WebAppFiles` uses.
- [Auth and identity](auth-and-identity.md) — the OAuth flow an app's sign-in runs.
- [Permissions & scoping](permissions-and-scoping.md) — how the group anchor decides who may write.
- [Audit trail](audit-trail.md) — the `app.publish` row.
- [Configuration](configuration.md) and [Deployment](deployment.md) — the ini keys and the appliance layout.