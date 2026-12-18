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
| `git.ls` | `{ worktree?, prefix? }` | `{ head, files: [{path, version, size}] }` |
| `git.changes` | `{ worktree }` | `{ head, trunk, base, files: [{path, status, version, old_version}] }` |
| `git.write` | `{ worktree?, path, content_b64, message, author_name?, author_email? }` | `{ worktree, commit }` |
| `git.worktrees.list` | `{}` | `{ worktrees: [{id, branch, path}] }` |
| `git.worktrees.create` | `{ from?, name }` | `{ worktree }` (id string) |
| `git.worktrees.delete` | `{ worktree }` | `{ ok: true }` |
| `git.worktrees.merge` | `{ worktree, delete_after?, author_name?, author_email? }` | `{ merged, commit }` or `{ conflict: true, files }` |
| `git.log` | `{ worktree?, path, limit? }` | `{ history: [{sha, date, message}] }` (newest first) |
| `git.show` | `{ worktree?, sha, path }` | `{ diff }` (unified, truncated past 32 KB) |

- **Versions.** A version is the git blob id of a file's exact bytes
  (`git hash-object`). `git.read` returns it; passing `version` reads that
  blob back (ignoring `worktree` and `path`), so a client can fetch the base
  of a three-way merge. An unknown or malformed version is an error.
  `git.ls` lists every tracked file at a worktree's HEAD in one call.
  `git.changes` lists a draft's own changes since its merge base with trunk
  (`A`, `M` or `D`; renames are a `D` plus an `A`).
- **Partial clone.** The repo is cloned with `--filter=blob:none` (full
  history, blobs on demand; a remote that refuses the filter gets a full
  clone). A shallow clone left by an older version is converted in place on
  startup with a one-time history fetch.
- **Empty `worktree`** = the default branch. Reads serve it; a **write**
  with no worktree branches off it and returns the new worktree id
  (`<username>-<first 15 slug chars of the commit message>`).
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

# merge the draft back
curl -s -X POST http://localhost:8080/plugin/git.worktrees.merge \
  -H "Authorization: Bearer <user-key>" \
  -d '{"worktree":"ada-clarify-refund","delete_after":true}'
```

The garnish client wraps these in a typed `gitops` package so the editor
calls `Read/Write/Merge` regardless of whether the backend is git or
object storage.
