# plugins / git

Part of [plugin context pages](../index.md). The git plugin is the
git-backed file backend: it clones a repository, serves its files via real
worktrees (so a read is a plain file read), and lets clients edit through
draft worktrees that merge back into the default branch — all behind the
server's reverse-RPC proxy, so clients only ever talk to the server.

It is a conceptual superset of the file protocol: read / write / list /
delete, plus worktree management (list / create / delete / merge). It
registers `ModeExclusive` — it owns the repo, so a second registrant is
rejected. Commit authorship comes from the server-vouched identity
(`IdentityFromContext`), never the request body.

## Handlers

- `git.read { worktree?, path?, version? }` — file content as `content_b64`
  plus its `version` (the git blob id of the bytes). An empty worktree means
  the default branch. With `version`, it reads that blob back and ignores
  `worktree` and `path`.
- `git.ls { worktree?, prefix? }` — `{ head, files: [{path, version, size}] }`:
  every tracked file at the worktree's HEAD, in one call.
- `git.changes { worktree }` — `{ head, trunk, base, files: [{path, status,
  version, old_version}] }`: a draft's own changes since its merge base with
  trunk (`A`, `M`, `D`).
- `git.commit { worktree?, from?, expect_head?, allow_empty?, draft_name?, message, ops }` —
  several writes and removes as one commit and one push, under the repo lock.
  Each op may carry the `base` version its caller read (`""` = must not
  exist). If any base differs, nothing is written and the answer is
  `{status: "stale", head, stale: [{path, base, current}]}`; if the draft's
  HEAD is not `expect_head`, it is `{status: "moved", head}`. Otherwise it is
  `{status: "committed", worktree, branch, commit, created, pushed, versions}`.
  Refusals are answers with a status because a plugin error carries no data.
  A failure part-way (an op, the commit, the push) rolls back: a new draft is
  deleted, an existing one reset to its old HEAD, so the clone never keeps a
  commit origin lacks. `rename` ops are refused as `UNSUPPORTED` for now.
  `merge_trunk` (existing draft only) folds a trunk commit into the draft as a
  merge commit (second parent), so a publish conflict is resolved inside the
  draft: `ops` may be empty, clean files arrive unchanged, every conflicted
  file must be covered by a write or remove op else `{status: "conflict",
  head, trunk, files}` lists the unresolved ones (nothing written), and a
  commit not on trunk answers `{status: "trunk_moved", trunk}`. The details
  branch is untouched. `allow_empty` (new draft only) permits no `ops`: the
  draft gets one empty commit, so a draft made before anything is saved to it
  still has a first commit and a recorded creator (the wiki's
  `wiki.draft.create`).
- `git.write { worktree?, path, content_b64, message }`, `git.remove
  { worktree, path }`, `git.rename { worktree, oldPath, newPath }` — single-op
  commits on the same path, so all three push. With no worktree, a commit or
  write starts a new draft named `<user>-<slug of the message's first line>`
  (or the slug of `draft_name`), with `-2`, `-3` appended when the name is
  taken locally or on origin.
- `git.worktrees.list {}`, `git.worktrees.create { from?, name }`,
  `git.worktrees.delete { worktree }`, `git.worktrees.merge { worktree,
  delete_after? }` — draft lifecycle. A merge first fetches origin and
  levels main with it. A conflict aborts (main stays clean) and returns the
  conflicted files; resolution is out of band. A failed push resets main to
  origin and returns an error; the draft is kept either way. A merge that
  lands publishes `git.changed`, as a pull that advances the branch does.
- `git.publish { worktree, expect_head, expect_trunk?, message?,
  delete_after? }` — the guarded merge (default `delete_after` true). It
  merges only if the draft is still at `expect_head` (else `{status:"moved",
  head}`) and origin's trunk is still `expect_trunk` when given (else
  `{status:"trunk_moved", trunk}`); nothing is touched in either case. A
  conflict answers `{status:"conflict", trunk, files:[{path, base_version,
  draft_version, trunk_version}]}`, each version readable with `git.read
  {version}`. A landed publish answers `{status:"published", commit,
  trunk_before, trunk_after}`, fires `git.changed` once and deletes the draft
  and its details. Roles: `git_writer` and `git_publisher` are both `invoke git.*`
  for now. Follow-up: narrow `git_writer` (no publish, merge or delete) once
  operators have assigned `git_publisher`.

The repo is a partial clone (`--filter=blob:none`): full history, blobs
fetched on demand. A shallow clone from an earlier version is converted in
place on startup.

File content is base64 in both directions, so any file type round-trips
byte-exact. Draft branches push to origin under a configurable prefix
(`garnish-draft/<id>` by default) so drafts survive a plugin restart
without backing up the plugin's disk.

## Cuts (v1)

Conflicts fail rather than resolve. Drafts are public — no per-user scoping
yet (identity is still recorded as commit author). No garbage collection of
stale worktrees yet.

## The search plugin reads through here

The search plugin's git driver reaches file content via this plugin's
handlers through the server proxy — no second clone, no deploy key. This
is the concrete case of the composition the [wiki](../wiki/wiki.md) page also
shows: plugins calling plugins, with the server authenticating every hop.

## Permissions manifest

What this plugin may touch is declared in
[`plugins/git/permissions.txt`](../../../../plugins/git/permissions.txt):
one `<action> <resource>` grant per line, announced at registration and recorded as `declared_permissions`, materialised when an operator approves the AccessRequests ticket the server files (see [Plugins](../../plugins.md) (Permissions)).

## See also

- [Plugins](../../plugins.md) — the plugin model, auth, and the request envelope.
- [Files & storage](../../files-and-storage.md) — the other file backend.
- [wiki](../wiki/wiki.md) — composes this plugin for its page bodies.

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/git"}
filter: {"component": {"_in": ["plugins", "plugins/git"]}}
```
