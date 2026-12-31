# git plugin

A git-backed file plugin for the codegen server. It clones a git
repository, serves its files, and lets clients edit through **draft
worktrees** that merge back into the default branch — all behind the
server's reverse-RPC proxy, so clients only ever talk to the server.

It's a conceptual **superset of the file protocol**: read / write /
list / delete, plus worktree management.

## How it fits

```
client → server  POST /plugin/git.<op>      (authenticated)
server → plugin  rpc.request (+ verified identity envelope)
plugin           operate on the cloned repo / worktrees
plugin → server  rpc.response
server → client  result            (server records duration for quota)
```

The plugin opens **one** WebSocket to the server, registers its handlers
`exclusive` (it owns the repo), and serves requests. The server injects
the **verified user** into every request; the plugin reads it via
`plugin.IdentityFromContext` for commit authorship and the worktree id —
it never trusts identity from the request body.

## Handlers

| Handler | Request | Response |
|---|---|---|
| `git.read` | `{ worktree?, path?, version? }` | `{ content_b64, version }` |
| `git.read_many` | `{ versions: [id] }` | `{ files: {version: content_b64}, rest: [id], too_large: [{version, size}] }` |
| `git.ls` | `{ worktree?, prefix? }` | `{ head, files: [{path, version, size}] }` |
| `git.changes` | `{ worktree }` | `{ head, trunk, base, files: [{path, status, version, old_version}] }` |
| `git.commit` | `{ worktree?, from?, expect_head?, merge_trunk?, allow_empty?, draft_name?, message, ops, author_name?, author_email? }` | `{ status: "committed", worktree, branch, commit, created, pushed, versions }`, `{ status: "stale", worktree, head, stale }`, `{ status: "moved", worktree, head }`, `{ status: "conflict", worktree, head, trunk, files }` or `{ status: "trunk_moved", worktree, head, trunk }` |
| `git.write` | `{ worktree?, path, content_b64, message, author_name?, author_email? }` | `{ worktree, commit, version }` |
| `git.remove` | `{ worktree, path }` | `{ ok: true }` |
| `git.rename` | `{ worktree, oldPath, newPath }` | `{ ok: true }` |
| `git.drafts.list` | `{}` | `{ drafts: [{id, branch, head, updated, ahead, pushed, meta_version, details?}] }` |
| `git.drafts.meta.read` | `{ worktree, names?, prefix? }` | `{ version, files: {name: content_b64} }` |
| `git.drafts.meta.write` | `{ worktree, base?, ops: [{op: "put"\|"append"\|"delete", name, content_b64?}] }` | `{ status: "written"\|"stale", version }` |
| `git.worktrees.list` | `{}` | `{ worktrees: [{id, branch, path}] }` |
| `git.worktrees.create` | `{ from?, name }` | `{ worktree }` (id string) |
| `git.worktrees.delete` | `{ worktree, expect_head? }` | `{ ok: true }`; with `expect_head`, `{ ok: true, status: "deleted" }` or `{ status: "moved", head }` |
| `git.worktrees.merge` | `{ worktree, delete_after?, author_name?, author_email? }` | `{ merged, commit }` or `{ conflict: true, files }` |
| `git.publish` | `{ worktree, expect_head, expect_trunk?, message?, delete_after? (default true), author_name?, author_email? }` | `{ status: "published", commit, trunk_before, trunk_after }`, `{ status: "moved", head }`, `{ status: "trunk_moved", trunk }` or `{ status: "conflict", trunk, files: [{path, base_version, draft_version, trunk_version}] }` |
| `git.log` | `{ worktree?, path, limit?, versions? }` | `{ history: [{sha, date, message, author, version}] }` (newest first, at most 100; `version` is the file as that commit left it, for `git.read`, `""` where it was deleted). With `versions: true` only what the branch itself got: a merge is one entry, whatever it brought, and each entry also has `authors` (of a merge, who made its changes), `before` (the file's blob id before it, `""` for no file) and `diff`; a last entry with a `before` has older ones behind it |
| `git.times` | `{ worktree? }` | `{ head, files: {path: date} }`: when every file last changed, in one call |
| `git.show` | `{ worktree?, sha, path }` | `{ diff }` (unified, truncated past 32 KB) |
| `git.contains` | `{ commit }` | `{ status: "contained"\|"not_contained"\|"unknown", trunk }` |

- **Versions.** A version is the git blob id of a file's exact bytes
  (`git hash-object`). `git.read` returns it; passing `version` reads that
  blob back (ignoring `worktree` and `path`), so a client can fetch the base
  of a three-way merge. An unknown or malformed version is an error.
  `git.ls` lists every tracked file at a worktree's HEAD in one call.
  `git.changes` lists a draft's own changes since its merge base with trunk
  (`A`, `M` or `D`; renames are a `D` plus an `A`).
- **Many reads.** `git.read_many` reads up to 5000 blobs by version with one
  `git cat-file --batch`, so a client that listed a folder with `git.ls` loads
  it in few calls. A repeated id is answered once. Files are answered in
  request order until the next would pass 5 MiB of content
  (`gitrepo.ReadManyBudget`); the remaining ids are `rest`, to ask for again,
  and every call answers or refuses at least one. A blob over 5 MiB by itself
  is listed in `too_large` with its size, for `git.read`. A malformed or
  unknown id, or one that is not a blob, fails the call with an error naming
  it. Blobs the partial clone lacks are fetched from origin in one fetch.
- **Partial clone.** The repo is cloned with `--filter=blob:none` (full
  history, blobs on demand; a remote that refuses the filter gets a full
  clone). A shallow clone left by an older version is converted in place on
  startup with a one-time history fetch.
- **`git.commit`** applies several ops (`{op: "write", path, content_b64,
  base?}`, `{op: "remove", path, base?}`) as **one commit and one push**,
  under the repo lock. A `base` is the version the caller read (`""` = the
  file must not exist); if any base differs, nothing is written and the
  answer is `status: "stale"` with `stale: [{path, base, current}]`. An
  absent base is not checked. `expect_head` (existing draft) answers
  `status: "moved"` when the draft's HEAD differs; `from` (new draft)
  branches off exactly that trunk commit. A path appears in one op only;
  a remove of a folder removes everything under it. `rename` ops are refused
  as `UNSUPPORTED` for now. Stale and moved are answers, not errors, because a
  plugin error carries no data. `merge_trunk` (existing drafts only) is a full
  trunk commit id, normally the `trunk` a `git.publish` conflict named: the
  commit becomes a merge of the draft head and that commit (second parent),
  `ops` may be empty, and files git merges cleanly arrive unchanged. Every
  conflicted file must be covered by a `write` or `remove` op (bases are
  checked against the draft head), else the answer is `{status: "conflict",
  worktree, head, trunk, files: [{path, base_version, draft_version,
  trunk_version}]}` listing the unresolved files, with nothing written. A
  commit that is not on trunk answers `{status: "trunk_moved", trunk}`. The
  details branch is untouched; the answer's `merged` is true when the merge
  commit was made. `meta` (new drafts only) adds details ops to
  the draft's first details record.
- **Draft details.** Each draft has a details branch,
  `<prefix>-meta/<id>` (`garnish-draft-meta/<id>`): an orphan branch that
  shares no history with trunk, is never checked out and is never merged, so
  publish cannot carry its files to trunk. Its files are opaque to git (the
  wiki defines them: `draft.json` with creator, created time, assignee and
  name; `comments.jsonl`; `review/...`). A new draft always gets a
  `draft.json` with the creator (the commit author's email) and created time,
  pushed together with the draft in one atomic push. `git.drafts.meta.write`
  makes one plumbing commit per call, under the repo lock, and pushes it,
  rolling back if the push fails. `put` with `base` (the `version` read; `""`
  = no details yet) is a compare-and-swap: a mismatch answers `stale` with the
  current version. `append` adds bytes to the end of a file under the lock, so
  concurrent comments never need `base` and never lose each other. Details are
  deleted with the draft: by `git.worktrees.delete`, and by a landed
  `git.worktrees.merge` with `delete_after`, locally and on origin. A conflict
  or failed push keeps them. `git.drafts.list` shows each draft's `ahead` (its
  own commits), `pushed` (false while the local branch differs from origin),
  `meta_version` and `details` (its `draft.json`).
- **Details names.** A details file name is a relative forward-slash path of
  at most 1024 bytes (`review/guides/setup.md.json`); any Unicode is fine. It
  is refused, never rewritten, if it has an empty, `.`, `..` or `.git` (any
  case) segment, a leading or trailing slash, a backslash or a control
  character. This holds for every write op and for the `names` of a read. A
  write that would leave one name both a file and a folder is refused whole.
  `delete` of a folder name removes everything under it.
- **Filtered reads.** `git.drafts.meta.read` returns every file unless `names`
  (exact names) or `prefix` (a plain string prefix of the name) narrows it;
  with both, the union. A name that does not exist is absent, `names: []`
  returns no files, an empty `prefix` counts as absent, and `version` is the
  details branch commit either way. Only returned files' blobs are read.
- **Restore.** On startup (`Open`) the plugin fetches every
  `<prefix>/*` and `<prefix>-meta/*` branch from origin, gives each draft a
  worktree and each details branch a local branch, and fast-forwards any that
  are behind. A branch that is ahead of origin is pushed, never reset; one that
  has diverged, or whose origin branch is gone, is kept and logged. It is
  idempotent, so a lost disk loses nothing that reached origin.
- **All-or-nothing.** If an op, the commit or the push fails, a new draft is
  deleted and an existing one is reset to its old HEAD, and the call returns
  an error: the clone never keeps a commit origin lacks. `git.write`,
  `git.remove` and `git.rename` are single-op commits on the same path, so
  all of them push.
- **Empty `worktree`** = the default branch. Reads serve it; a commit or
  write with no worktree branches off it and returns the new draft id:
  `<user>-<slug of the message's first line>` (cut at a dash to 60
  characters), or the slug of `draft_name`. A taken id (a local draft or a
  draft branch on origin) is never reused: `-2`, `-3` and so on are
  appended. Empty names and `main`, `master`, `HEAD` or the default branch
  are refused.
- **Authorship** comes from the verified identity envelope; `author_name` /
  `author_email` let a trusted calling plugin (the wiki) forward its end
  user instead. Never accepted from end-user bodies.
- File content is **base64** in both directions (`content_b64`), so any
  file type round-trips byte-exact.
- Draft branches are pushed to origin under a configurable prefix
  (`garnish-draft/<id>` by default) so drafts survive a plugin restart
  without backing up the plugin's disk.

## v1 cuts

- **Conflicts fail.** A merge conflict aborts (main stays clean) and
  returns the conflicted files; the draft is kept; resolution is out of band.
- **Publish is all-or-nothing.** A merge first fetches origin and puts the
  main checkout level with origin's default branch (the checkout never holds
  local-only work, so a reset loses nothing), then merges and pushes. If the
  push fails, main is reset to origin, the draft and its worktree are kept
  (even with `delete_after`), and the call returns an error saying the publish
  did not land. A merge that lands also publishes `git.changed`, because the
  timed pull would see nothing new.
- **Guarded publish.** `git.publish` is the same merge with two checks and
  richer answers, all under the repo lock. `expect_head` (required) is checked
  first: a draft that is no longer at the validated commit answers `moved`
  and nothing is touched. `expect_trunk` (optional) is checked after the
  fetch: a different origin trunk answers `trunk_moved`. A conflict lists, per
  file, the merge-base, draft and trunk versions (empty when a side lacks the
  file), each readable through `git.read {version}`. A landed publish fires
  `git.changed` once and, unless `delete_after` is false, deletes the draft and
  its details (locally and on origin). A push failure is an error, main is
  reset and the draft and details are kept. `git.worktrees.merge` runs the
  same code with neither check.
- **Guarded delete.** `git.worktrees.delete` with `expect_head` deletes only a
  draft still at that commit, here and on origin; otherwise it answers `moved`
  and deletes nothing. Without it the draft goes whatever it holds.
- **Published or not.** `git.contains` tells whether a commit is in trunk's
  history. A publish is always a merge, so a draft's last `head` tells a
  published draft from a discarded one after both are deleted.
- **Roles.** `git_reader` browses; `git_writer` and `git_publisher` are both
  `invoke git.*` today, so existing writers keep `git.worktrees.merge` and
  `git.worktrees.delete` and gain `git.publish`. Follow-up: narrowing
  `git_writer` (removing publish, merge and delete) is a later, deliberate
  change, made once operators have assigned `git_publisher`. The wiki plugin
  reaches git with its own plugin grants, not these roles.
- **Drafts are public** — no per-user scoping yet (identity is still
  recorded as the commit author).
- **No garbage collection** of stale worktrees yet.

## Registration

There is no API key to register or store. A plugin on the server's host
gets an ephemeral key from the server's bootstrap endpoint at startup
(`plugin.Connect`); a plugin on another host redeems a one-time enrol
token (`go run ./cmd/omni enroll-token --name git-plugin`), kept as
`OMNI_ENROLL_TOKEN` in `/etc/omni/git-plugin.secrets` (dev:
`configs/git-plugin.secrets`, gitignored).

## Run

Configuration is the ini file (`/etc/omni/git-plugin.ini`, dev
`configs/git-plugin.ini` plus the `.dev.ini` and `.local.ini` layers);
the environment is never read.

```sh
go run .                                  # reads configs/git-plugin*.ini
go run . --endpoint http://localhost:8080/query
```

Keys:

| Key | Required | Default | Notes |
|---|---|---|---|
| `OMNI_ENDPOINT` | yes | — | server `/query` URL (WS derived from it); `--endpoint` overrides |
| `GIT_REPO_URL` | yes | — | the git remote to clone/serve |
| `GIT_SSH_KEY` | no | — | SSH deploy-key path; when set, drives git's ssh with it |
| `GIT_REPO_DIR` | no | `./.garnish-git` | local clone + worktree root |
| `GIT_DRAFT_PREFIX` | no | `garnish-draft` | origin branch prefix for drafts |
| `GIT_PULL_INTERVAL` | no | `5m` | fast-forward pull cadence |
| `GIT_COMMAND_TIMEOUT` | no | `2m` | a git command that takes longer is stopped |
| `GIT_CLONE_TIMEOUT` | no | `30m` | the same for the first clone |

**Origin credentials** (push access for drafts/merges): prefer an **SSH
deploy key** — an SSH `GIT_REPO_URL` (`git@host:org/repo.git`) plus
`GIT_SSH_KEY` carries no secret in the URL, so nothing leaks through the
logs or the clone's `.git/config`, and a deploy key is scoped to one
repo. The HTTPS alternative is a tokenless URL plus a git credential
helper feeding a project access token from the env. **Never embed a
token in `GIT_REPO_URL`** — the plugin redacts `user:pass@` before
logging, but a token in the URL still lands in `.git/config` on disk.

First start clones the repo (slow — that's the warm-up); subsequent
starts reuse `GIT_REPO_DIR`.

## Client example (through the server)

```sh
# read a file from the default branch
curl -s -X POST http://localhost:8080/plugin/git.read \
  -H "Authorization: Bearer <user-key>" \
  -d '{"path":"handbook/finance/refunds.md"}'

# edit it — creates a draft worktree, returns its id
curl -s -X POST http://localhost:8080/plugin/git.write \
  -H "Authorization: Bearer <user-key>" \
  -d '{"path":"handbook/finance/refunds.md","content_b64":"<base64>","message":"Clarify refund window"}'

# several files in one commit, refused as stale if refunds.md changed since it was read
curl -s -X POST http://localhost:8080/plugin/git.commit \
  -H "Authorization: Bearer <user-key>" \
  -d '{"worktree":"ada-clarify-refund-window","message":"Link the refund pages","ops":[
        {"op":"write","path":"handbook/finance/refunds.md","content_b64":"<base64>","base":"<version read>"},
        {"op":"remove","path":"handbook/finance/old-refunds.md"}]}'

# merge the draft back
curl -s -X POST http://localhost:8080/plugin/git.worktrees.merge \
  -H "Authorization: Bearer <user-key>" \
  -d '{"worktree":"ada-clarify-refund-window","delete_after":true}'
```

The garnish client wraps these in a typed `gitops` package so the editor
calls `Read/Write/Merge` regardless of whether the backend is git or
object storage.
