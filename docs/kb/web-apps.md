# Web apps

omni serves one web app — the *main app* — at its `/` catch-all. The app is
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
  version: publishing is a root-group operation.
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

`POST /apps/publish {"version_id": "<uuid>"}` publishes one version of the
main app. The refusal order is the contract:

From a build machine, use the CLI instead of calling the route by hand:

    OMNI_API_KEY=<key> omni app publish -server https://codega.io -dir web/dist [-group <handle>] [-label <text>]

The key is read from `OMNI_API_KEY` only (never a flag, never printed).
For garnish, publish its built app with `-dir garnish/web/dist`. The command
reads the caller's id from `viewer`, creates a version with `createdBy` set
to that id, uploads every regular file under `-dir` (nested included) by
requesting, PUTting and confirming each file, then calls `POST /apps/publish`
and prints the version id and the reply's `url`.

To roll back, publish again with an earlier build directory, or call
`POST /apps/publish` with the earlier version id.

| Status | When |
|---|---|
| `405` | not a POST |
| `401` | no caller |
| `503` | `OMNI_APPS_DIR` unset (publishing disabled) or no file storage wired |
| `400` | missing `version_id` |
| `404` | the version does not exist |
| `403` | the caller lacks `write` on `webapps` reaching the version's group |
| `400` | the version belongs to a group other than the root group — only the main app can be published |
| `400` | an unsafe path (traversal, absolute, backslash, empty), a path claimed by two rows, an unconfirmed upload, or a set with no `index.html` |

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

The app surface carries the same security headers and CSP as the static
webapp directory: `nosniff`, `no-referrer`, `DENY` framing, and a CSP that
pins the app's API origin.

---

## Configuration

| Name | Meaning | Default |
|---|---|---|
| `OMNI_APPS_DIR` | Where published versions are staged and served from. Empty disables publishing — the route answers `503`. | `/var/lib/omni/apps` (production ini); empty in dev |
| `OMNI_WEBAPP_DIR` | The static directory served until a version goes live. | unset |

`OMNI_APPS_DIR` lives under `/var/lib/omni`, which the service unit already
grants `omni-app` write access to — no extra packaging is needed for
publishing to work.

---

## See also

- [Files & storage](files-and-storage.md) — the upload flow `WebAppFiles` uses.
- [Permissions & scoping](permissions-and-scoping.md) — how the group anchor decides who may write.
- [Audit trail](audit-trail.md) — the `app.publish` row.
- [Configuration](configuration.md) and [Deployment](deployment.md) — the ini keys and the appliance layout.