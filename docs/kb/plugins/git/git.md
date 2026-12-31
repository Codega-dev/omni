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
- `git.read_many { versions: [id] }` — `{ files: {version: content_b64},
  rest: [id], too_large: [{version, size}] }`: many blobs by version in few
  calls, for a client loading what `git.ls` listed. At most 5000 ids a call; a
  repeated id is answered once. Files are answered in request order up to
  5 MiB of content, the other ids come back in `rest` to ask for again, and a
  blob bigger than 5 MiB is in `too_large` (read it with `git.read`). A
  malformed or unknown id, or one that is not a blob, fails the whole call and
  is named. Blobs not yet local are fetched in one fetch.
- `git.ls { worktree?, prefix? }` — `{ head, files: [{path, version, size}] }`:
  every tracked file at the worktree's HEAD, in one call.
- `git.times { worktree? }` — `{ head, files: {path: date} }`: when every file last
  changed, by its newest commit's time (merges do not count), in one walk of the
  history. It is `git.log` with `limit: 1` for all files at once.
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
  file must be covered by a write or remove op (a `remove` may name a file only the
  trunk commit still has, which keeps the draft's deletion) else `{status: "conflict",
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
- `git.write { worktree?, path, content_b64 | file_id, sha256?, message }` — a write
  with no worktree branches off the default branch and returns the new
  worktree id. Exactly one of `content_b64` and `file_id` must be set. With
  `file_id` the bytes come from a confirmed Files upload instead of the
  request body, and with `sha256` (lower-case hex) they must be the ones the
  caller checked: other bytes are `NOT_ALLOWED` and nothing is written.
- `git.stat { worktree?, path } -> { exists, size, sha256 }` — whether a path
  exists, its size and the lower-case hex sha256 of its bytes, without
  sending them. A missing file answers `{ exists: false }`; a directory is an
  error.
- `git.status {}` → `{ repositories: [{ repo, url, branch, commit, subject, author, at, ahead,
  behind, drafts, pulled_at?, error? }] }`: how every repository stands that the caller may
  use. `error` is why one is not open, or why its last pull failed. For whoever looks after
  the server: no `git_reader` has it, as it names the remotes.
  With `rows: true` it answers rows, for the page `repositories` (`pages/repositories.glimmer.go`),
  a card for an operator's screen with a pull and, where origin was rewritten, a reset.
- `git.pull { repo?, reset? }` → `{ changed, commit, drafts }`: the timed pull now, with the
  drafts that origin has and the clone has not. A pull refuses to follow a default branch whose
  history was rewritten on origin; `reset: true` follows it, and drops the commits that only the
  clone has. `git.changed` is published either way, so subscribers look again.
- `git.export { worktree?, path, group_id } -> { file_id, sha256, size }` or
  `{ missing: true }` — copies a file into Files storage. `group_id` is
  required. A missing file answers `{ missing: true }`.
- `git.drafts.meta.read { worktree, names?, prefix? }` — `{ version, files:
  { name: content_b64 } }`: the files of a draft's details branch, a side
  branch (`<prefix>-meta/<id>`) that is never checked out or merged.
  `version` is that branch's commit (`""` = none yet). With neither `names`
  nor `prefix`, every file; `names` picks exact names, `prefix` every name
  starting with that string, both together the union. A name that does not
  exist is absent, `names: []` picks nothing and an empty `prefix` counts as
  absent. Only the returned files' blobs are read.
- `git.drafts.meta.write { worktree, base?, ops: [{op, name, content_b64?}], author_name?, author_email? }`
  — `{ status: "written" | "stale", version }`: `put`, `append` and `delete`
  ops, in order, as one commit and one push under the repo lock; a failed
  push saves nothing. `base` is the `version` the caller read (`""` = no
  details yet): if it differs, the answer is `stale` with the current version
  and nothing is written. Without `base`, concurrent appends all survive.
  `content_b64` is required for `put` and `append`. A `delete` of a folder
  name removes everything under it. The commit's author is the one a calling
  plugin forwards, as in `git.commit`, else the caller.
- Details names may hold folders (`review/guides/setup.md.json`, any
  Unicode), at most 1024 bytes. A read's `names` and every write op refuse an
  empty, `.`, `..` or `.git` (any case) segment, a leading or trailing slash,
  a backslash and control characters; a write that would leave a name both a
  file and a folder is refused whole. Discarding or publishing a draft deletes
  its whole details branch, locally and on origin.
- `git.worktrees.list {}`, `git.worktrees.create { from?, name }`,
  `git.worktrees.delete { worktree, expect_head? }`, `git.worktrees.merge
  { worktree, delete_after? }` — draft lifecycle. A merge first fetches origin and
  levels main with it. A conflict aborts (main stays clean) and returns the
  conflicted files; resolution is out of band. A failed push resets main to
  origin and returns an error; the draft is kept either way. A merge that
  lands publishes `git.changed`, as a pull that advances the branch does.
- A delete without `expect_head` removes the draft whatever it holds and
  answers `{ok: true}`. With it, as in `git.publish`, the draft must still be
  at that commit, else the answer is `{status: "moved", head}` and nothing is
  deleted, here or on origin; a delete that goes ahead answers `{ok: true,
  status: "deleted"}`. A commit only origin's copy of the branch has counts as
  moved too, and `head` is then that commit. Origin's branch is deleted first,
  and only while it is where the check found it, so a push landing meanwhile
  is kept. If origin cannot be asked or refuses, the call is an error and the
  draft stays. An empty `expect_head` is an error, not a delete without a
  check. The details are not part of the check and go with the draft.
- `git.contains { commit }` — `{ status, trunk }`: whether a commit is in the
  default branch's history. `contained`: it is. `not_contained`: the commit is
  known and origin's default branch does not have it. `unknown`: no commit
  with that id is known (mistyped, or gone some time after its draft was
  deleted). `trunk` is the commit it was checked against. Publishing and
  merging keep a draft's commits, so a draft's last `head` is `contained` once
  it is published, also after the draft is deleted. A draft with no commit of
  its own sits on a commit of the default branch and so is always
  `contained`; one merged outside omni by squash or rebase is not. The clone
  answers `contained` itself; the other two fetch origin first, and if that
  fails the call is an error, never a `not_contained`. `commit` is a full
  40-character id; anything else is an error. Granted to `git_reader`.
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

A `worktree` is a draft's id: one plain name, never a path. Every handler checks it
the same way and answers "unknown worktree" for anything else.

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
channel, whose [message size](../../plugins.md#reverse-rpc-handlers-and-registration-modes)
is limited, and both paths are capped
instead at omni's 50 MB upload limit for one file.

Exports are content-addressed per group: a file is stored as
`<sha256><extension>` in the group's root `.git-export` folder, so the same
image uploads once per group and later exports reuse the row for 6 days.
Exports live 7 days: an hourly sweep deletes every copy older than that, its
bytes and those of an export that broke off included, and a later read exports
again. A delete that fails is skipped and retried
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

## A git command that hangs

The plugin runs one git command at a time for a repository, so one that hangs, on an
origin that stopped answering for instance, would hold up everybody. `GIT_COMMAND_TIMEOUT`
(2 minutes) is how long one may take, and `GIT_CLONE_TIMEOUT` (30 minutes) how long the
first clone may. After that git is told to stop, together with the ssh or https helper it
started, and killed if it does not within 5 seconds. The call fails with an error that
names the setting, and what a fetch had received so far is removed.

- git and ssh never ask a question: where one needs a password or a passphrase, the call
  fails at once. Use a deploy key without a passphrase, an ssh agent or a credential helper.
- A pull is tried again at the next interval. Where every one is stopped, the origin is
  too slow for the setting: raise it. `git.status` has the error of the last pull.
- A save or a publish that was stopped is undone, unless origin turns out to have it: then
  it counts. Where origin cannot be asked, or takes it only later, it is there all the
  same: the next pull shows such a publish. The next save of such a draft brings the draft
  to where origin has it and answers `moved` (an error without `expect_head`), and the one
  after that is saved; its details do the same, with `stale`.
- A publish whose plugin died before the push is undone when the plugin starts again, before
  anybody reads. The draft is still there.
- A plugin that is told to end (Ctrl-C, SIGTERM) stops the git that runs in the same way.
- A pull that was stopped while it wrote files can leave the clone's own checkout half
  way, and later pulls refuse. A publish puts it right, and so does `git.pull` with `reset`.

A git that is told to stop takes its lock files with it. One that dies with the machine, or
for want of memory, can leave a `*.lock` file, and then every command that needs it
fails with git's own message, which names the file. Remove it once no git runs in the
repository directory. The plugin does not: it cannot tell whether somebody else's git holds
the lock.

## Several repositories

`GIT_REPO_URL` is the first repository. `GIT_REPOSITORIES` lists others, as a JSON
list on one line; one plugin then serves them all:

```ini
GIT_REPOSITORIES = [{"name":"runbooks","url":"git@example.com:org/runbooks.git","ssh_key":"/etc/omni/runbooks-key","group_id":"…"}]
```

- Every handler takes `repo`, the name. Without it a call is about the first
  repository, so nothing changes for a caller that knows of one.
- With several, the grant to invoke a handler is not enough: a role somebody was given
  for one repository would open the rest. A person's grant has to reach the
  repository's group (`group_id`; `GIT_GROUP_ID` for the first), as asked of omni for
  every call. A repository without a group answers other plugins only, which is right
  for one the wiki plugin serves: people go through the wiki's roles.
- A repository somebody may not use is answered like one that does not exist
  (`NOT_FOUND`).
- `git.changed` carries `repo` for all but the first.
- Each has its own clone, `<repository directory>/repositories/<name>`, deploy key and
  turn of git operations. One that cannot be reached is tried again until it can, and
  the others answer meanwhile. The first is still what the plugin needs to start.
- A list that says something the plugin does not know leaves it unconfigured with the
  reason, rather than open to the wrong people.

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
