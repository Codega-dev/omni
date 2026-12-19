# plugins / wiki

Part of [plugin context pages](../index.md). The wiki plugin serves GLFM
markdown pages to garnish's wiki viewer. It reads page bodies from the file
store or through the [git](../git/git.md) plugin over HTTP, derives the sidebar
hierarchy from YAML front matter and directory structure, and serves page
content on demand.

No database tables are used — all state is in-memory: fully built on
startup, then reloaded incrementally on backend change events (and on
`wiki.refresh`), re-downloading only the files that actually changed. This
is the composition pattern the plugin model exists for: the wiki plugin
owns presentation (tree derivation, page serving) and reaches another
plugin for storage, with the server authenticating the hop.

## Handlers

- `wiki.tree {}` — the sidebar node list.
- `wiki.page { slug, draft? }` — `title`, `path`, and three views of the file:
  `body` (the page without front matter), `source` (the whole file exactly as
  stored: BOM, front matter, line endings) and `front_matter` (the raw block,
  `---` delimiters included, or `""`).
- `wiki.save { slug, body | source, remove_front_matter?, draft?, message? }` —
  send exactly one of `body` or `source`; both or neither is an error.
  `body` is the page without front matter, as `wiki.page` returns it: the
  server re-attaches the current file's front matter byte for byte (from the
  draft's worktree when `draft` is set, else the default branch). `source` is
  the whole file; if the current file has front matter and `source` has none
  the save is refused unless `remove_front_matter` is `true`. The content must
  A `body` that itself starts with a front-matter block is refused when the
  file already has front matter (send it as `source`); the content must
  be non-empty. A body that opens with `---` in a file with no front matter is
  written as is and may read back as front matter (known ambiguity).
- `wiki.image.read { slug, ref, draft? }` -> `{ path, file_id }` or
  `{ path, missing: true }` — answer a Files id for a page image, from the
  default branch or the draft named by `draft`. The page's file path is its
  slug plus `.md`, so no page lookup is needed and a page that exists only in
  a draft still resolves its images. `ref` is the markdown image reference
  (`images/x.png` resolves beside the page, e.g. `dept/images/x.png` for
  `dept/page`; `/images/x.png` resolves under `static/images/`) and only
  references `images.ResolveRef` accepts are exported, so no other repository
  file is served. The file is copied into Files storage through the git
  plugin's `git.export`, which picks the caller's billing group when it has
  one and otherwise the first of its groups in sorted order, so the caller can
  download it and repeated reads reuse the same export. No image byte crosses
  the plugin channel: the caller reads the bytes with `filesDownloadURL(file_id)`
  as the user. A path that does not exist answers `{ path, missing: true }`.
  Requires the git backend. Readers may call it: `wiki_reader` holds
  `invoke wiki.image.read`.
- `wiki.image.save { slug, ref, file_id, draft? }` ->
  `{ draft, path, ref, written }` — commit an uploaded image into the draft,
  numbering the name on a clash. The caller uploads the bytes to Files
  storage first (`requestUploadFiles`, PUT, `confirmUploadFiles`) and sends
  the upload's `file_id` here; no image byte crosses the plugin channel,
  because the git plugin pulls them from the blob store itself. `ref` is the
  markdown reference the page will use and must name a file directly under
  `images/` or `/images/`: `images/x.png` lands beside the page (e.g.
  `dept/images/x.png` for `dept/page`), `/images/x.png` lands in the shared
  `static/images/`. PNG, JPEG, GIF and the other image formats `images.Check`
  accepts are allowed, up to 25 MiB. The upload must be confirmed, belong to
  one of the caller's groups (the plugin's own key reaches every group, so
  the handler checks the user's memberships itself), and be within the size
  limit before anything is fetched. A name already holding the same bytes is
  reused, not written again (`written` false); a name holding other bytes is
  saved as `<stem>_1<ext>`, then `_2`, …, and the answer's `ref` is the
  request's prefix plus the name that landed, so the page links to the file
  actually saved. Each image is its own commit (`Add image <path>`). The
  answer's `draft` is the worktree the image landed in, forked off the
  default branch when the request had none; the page save rides it. Images
  are not pages, so nothing reloads. Requires the git backend, and only
  `wiki_editor` (`invoke wiki.*`) may call it.
- `wiki.draft.publish { draft }` — merge the draft into the default branch and
  push it. A conflict is an error that names the conflicted files; a push that
  did not land is an error too. Either way the draft is kept and the published
  pages unchanged. On success the answer is `{ "ok": true }`, the plugin
  reloads, and the git plugin's `git.changed` triggers a second, harmless
  reload.
- `wiki.refresh {}` — rebuild from the backend now.

There is no API key to manage: the plugin runs on the server's host and
takes an ephemeral key from the loopback-only `/plugin/bootstrap`
endpoint at startup.

## Permissions manifest

What this plugin may touch is declared in
[`plugins/wiki/permissions.txt`](../../../../plugins/wiki/permissions.txt):
one `<action> <resource>` grant per line, announced at registration and recorded as `declared_permissions`, materialised when an operator approves the AccessRequests ticket the server files (see [Plugins](../../plugins.md) (Permissions)).

## See also

- [Plugins](../../plugins.md) — the plugin model, auth, and the request envelope.
- [git](../git/git.md) — the file backend this plugin reads through.

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/wiki"}
filter: {"component": {"_in": ["plugins", "plugins/wiki"]}}
```
