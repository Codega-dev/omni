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
- `git.write { worktree?, path, content_b64 | file_id, message }` — a write
  with no worktree branches off the default branch and returns the new
  worktree id. Exactly one of `content_b64` and `file_id` must be set. With
  `file_id` the bytes come from a confirmed Files upload instead of the
  request body.
- `git.stat { worktree?, path } -> { exists, size, sha256 }` — whether a path
  exists, its size and the lower-case hex sha256 of its bytes, without
  sending them. A missing file answers `{ exists: false }`; a directory is an
  error.
- `git.export { worktree?, path, group_id } -> { file_id, sha256, size }` or
  `{ missing: true }` — copies a file into Files storage. `group_id` is
  required. A missing file answers `{ missing: true }`.
- `git.worktrees.list {}`, `git.worktrees.create { from?, name }`,
  `git.worktrees.delete { worktree }`, `git.worktrees.merge { worktree,
  delete_after? }` — draft lifecycle. A merge first fetches origin and
  levels main with it. A conflict aborts (main stays clean) and returns the
  conflicted files; resolution is out of band. A failed push resets main to
  origin and returns an error; the draft is kept either way. A merge that
  lands publishes `git.changed`, as a pull that advances the branch does.

The repo is a partial clone (`--filter=blob:none`): full history, blobs
fetched on demand. A shallow clone from an earlier version is converted in
place on startup.

File content is base64 in the request and answer bodies, so any file type
round-trips byte-exact. Draft branches push to origin under a configurable
prefix (`garnish-draft/<id>` by default) so drafts survive a plugin restart
without backing up the plugin's disk.

`file_id` and `git.export` move bytes the federated way: the caller sends a
Files id (or a group to export into), and the plugin mints its own presigned
URL and talks to the blob store directly. The bytes never cross the plugin
channel, which is capped at 8 MiB per message, and both paths are capped
instead at omni's 50 MB upload limit for one file.

Exports are content-addressed per group: a file is stored as
`<sha256><extension>` in the group's root `.git-export` folder, so the same
image uploads once per group and later exports reuse the row for 6 days.
Exports live 7 days: an hourly sweep deletes every copy older than that,
and a later read exports again. A delete that fails is skipped and retried
on the next sweep.

### Who may read a file's bytes

A caller whose identity kind is `plugin` or the server is trusted to have
checked its own user already (the server hands plugin callers every group).
Any other caller must belong to the group that owns the file, or the call
fails with `git: that file belongs to a group you are not in`.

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

The `file_id` and export paths need `read files`, `write files`,
`read folders` and `write folders` on top of the `write channel:git.changed`
grant, and the hourly sweep that deletes export copies older than 7 days
holds `delete files`. A new grant takes effect only after an operator
approves the AccessRequests ticket the server files for the changed
manifest.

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
