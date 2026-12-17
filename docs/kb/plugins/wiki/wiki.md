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

- `wiki.tree { draft?, include_hidden? }` — the sidebar node list. A page
  whose front matter says `hidden: true` (or `bookHidden: true`) is left out,
  and a hidden folder page leaves out its folder; the pages stay readable
  through `wiki.page` and by link. A folder with no page of its own and nothing
  visible in it is left out. With `draft` set, or `include_hidden: true`, the
  editor view is served: hidden pages stay in, marked `hidden: true`, so an
  editor sees them dimmed. Folder nodes carry `collapsed: true` unless their
  page says `bookCollapseSection: false`. Only a YAML boolean counts for these
  keys: `"true"` in quotes does not, and neither does `Hidden: true` (keys are
  matched exactly). `weight` wins over its alias `order`. The front matter is
  read with a real YAML parse; when the block is not valid YAML a line reader
  takes the same keys from plain `key: value` lines. Reading never changes the
  file: front matter is written back byte for byte.
- `wiki.meta_schema {}` — the front-matter keys the wiki acts on, as
  `{ fields, groups_in_use }`. `fields` is glimmer's `MetaSchema` JSON (`key`,
  `aliases`, `label`, `help`, `context_help`, `placeholder`, `type`, `required`,
  `read_only`, `yaml_only`, `applies_to`, `group`, `default_on`, `invert`,
  `wide`, `summary`, `standard`, `export`). Core keys: `title` (required),
  `description`, `weight` (alias `order`), `hidden` (alias `bookHidden`),
  `bookCollapseSection` (folder pages only), `owner`. Feature groups, which a
  host shows only where the feature is in use: `document-control`
  (`signatures` alias `approvers`, `signed` read only and `export: internal`,
  `hide_signatures`, `version`) and `manifests` (`partial`,
  `always_searchable`). Every other key is undefined and passes through
  untouched. `groups_in_use` lists the groups for which at least one page of
  the default branch uses one of the group's keys or aliases, spelled exactly;
  the answer does not vary by draft.
- `wiki.page { slug | path, draft?, version? }` — `title`, `path`, and three
  views of the file: `body` (the page without front matter), `source` (the
  whole file exactly as stored: BOM, front matter, line endings) and
  `front_matter` (the raw block, `---` delimiters included, or `""`). It also
  answers `version` (the git blob id of `source`'s bytes: send it back as
  `base_version` on a save) and `head` (the commit it was read at), plus `owner`, `doc_version` (the page's
  own `version` key, as written) and `hidden`. A page is
  named by `path` (`guides/setup.md`) or `slug` (the path without `.md`). With
  `draft` set the file is read from that draft, so a page that exists only in
  the draft is found. With `version` it serves that exact blob (the base of a
  three-way merge); `path` or `slug` then only label the answer.
- `wiki.save_many { draft?, draft_name?, message, expect_head?, files, deletes? }`
  — one atomic save of several pages through `git.commit`: one lock, one
  commit, one push, or nothing. Each `files` entry is `{ path | slug, body |
  source, remove_front_matter?, base_version? }` and each `deletes` entry is
  `{ path | slug, base_version? }`. `base_version` is the `version` the editor
  read: `""` means the page must not exist (a create), and a missing one is not
  checked (a page that does not exist is then refused). `message` is required.
  With no `draft` the commit starts a new draft named after `draft_name`, else
  the message; with `draft` it lands in that draft, optionally only if the draft
  is still at `expect_head`. The answer is always a success with a `status`:
  `saved` (`draft`, `commit`, `created`, `pushed`, `versions` mapping each
  touched path to its new version, `""` for a delete), `stale` (`stale:
  [{path, base_version, current_version}]`, nothing written) or `moved`
  (`head`, nothing written). A plugin error cannot carry data, so refusals the
  caller can act on are statuses. Malformed requests, the same path twice, and
  the front-matter guards below are errors. There is no validation yet.
- `wiki.save { slug | path, body | source, remove_front_matter?, base_version?, draft?, message? }`
  — the single-file form, answering `{ draft, version, commit }`. Send exactly
  one of `body` or `source`; both or neither is an error.
  `body` is the page without front matter, as `wiki.page` returns it: the
  server re-attaches the front matter of the file at `base_version` when sent,
  else of the current file (from the draft's worktree when `draft` is set,
  else the default branch), byte for byte. `source` is
  the whole file; if that file has front matter and `source` has none
  the save is refused unless `remove_front_matter` is `true`. The content must
  be non-empty. A `body` that itself starts with a front-matter block is
  refused when the file already has front matter (send it as `source`). A body
  that opens with `---` in a file with no front matter is written as is and may
  read back as front matter (known ambiguity). A page that does not exist is
  refused unless `base_version` is `""`. A save that sends `base_version` for a
  file that changed is an error (`NOT_ALLOWED`), never an answer a client that
  predates statuses could take for success; callers that send none are never
  refused for staleness.
- `wiki.page_path { folder?, title, folder_page?, draft? }` — `{ path, slug }`,
  the file a new page gets: the title's slug plus `.md` in `folder`, or with
  `folder_page` the folder `<folder>/<slug>/_index.md`. The slug lower-cases the
  title, turns white space and `_` into one `-`, drops every other character
  Hugo disallows (`&` is dropped, not spelled `and`), keeps Unicode letters,
  digits and marks, and is `untitled` when nothing is left. A name already used
  in the draft or on the default branch (case-insensitively, as a page or a
  folder) gets `-2`, `-3`, and so on. Nothing is written.
- `wiki.validate { draft?, files?: [{path, source}], removed?: [path], scope? }`
  — the findings of the pages a change touches: `{ head, trunk, files:
  [{path, findings}], counts: {errors, warnings, new_errors} }`. `draft` ""
  is trunk; `files` overlay unsaved page texts (whole source, front matter
  included) and `removed` lists pending deletes. A finding has the editor host
  validator's shape, `{severity, message, anchor: {kind, key, target,
  occurrence}, fixes: [{label, replace}]}`, with `occurrence` 0-based among a
  page's links (or images, counted apart) with the same target (document
  order, table cells in row order; zero is omitted), plus `code`, `line`,
  `column` and `new`. A page's findings list its front matter first, then its
  links and images in document order. Rules:
  - `broken_link` (error: the target names no page or file; relative,
    root-relative, slug, `_index`/`index` folder and percent-encoded forms
    resolve; external schemes and code are skipped), `broken_anchor` (error: no
    heading id on the target page, ids as goldmark's auto ids and `{#id}`
    attributes give) and `empty_link` (warning).
  - `broken_image` (error, anchor kind `image`): an image address that names no
    file of the draft or trunk. It is a file path: relative to the page's own
    folder (a folder page's too), or from the root when it starts with `/`;
    `/images/x` also leads to `static/images/x`; query, fragment and percent
    encoding are ignored. `icon:` and every other scheme, `data:`, `http(s):`,
    `//host`, `#anchor` and empty addresses are left alone. Fixes (at most
    three): a case-only correction, `/images/...` for a shared image the page
    reached by the wrong path, then files of the same name, nearest first.
    Adding or removing an image re-checks the pages that use it.
  - Front matter, when the plugin holds a schema (it does: the same fields
    `wiki.meta_schema` serves). Anchor kind `key` with the schema's defined
    key, or `file` (no key) for invalid YAML. Only defined keys are checked;
    an unknown key is never reported. `frontmatter_yaml` (error, whole file:
    not one block-style mapping of unique plain keys, the parser's message is
    in the text; the page gets no other front-matter finding),
    `frontmatter_required` (error: a missing, null or blank `title`, also on a
    page with no front matter), `frontmatter_type` and `frontmatter_choice`
    (errors: a value of the wrong type, or outside a choice field's list),
    `frontmatter_case` (warning: `Order`, `Description`; fix `replace` is the
    lower-case key, offered only when that key is not already present) and
    `frontmatter_bare_scalar` (warning: a number, boolean or date written bare
    in a text field, `version: 1.10` reads as 1.1; fix `replace` is the value as
    written, double-quoted). A field with `applies_to` ["folder"] is checked on
    `_index.md` and `index.md` only. The evaluator agrees with the editor's meta
    validator on every row of `plugins/wiki/testdata/schema_cases.json`.

  Fixes are offered only when unambiguous. `new` is true on the errors the
  change causes: the same (path, code, key, target) counted before and after,
  the extra ones, latest first, are new; so errors already in a page are not
  new, and the inbound links and images a delete breaks are, in the pages that
  hold them. Warnings are never new. Scope `change` (default) reports the
  overlay files and the pages linking to, or showing, any changed path, against
  the draft's head; scope `draft` validates the draft's tree against trunk over
  the paths it changed. Needs the git backend. Nothing is enforced yet.
- `wiki.inbound { draft?, paths: [path] }` — `{ links: [{from, to, target,
  occurrence, line, text}] }`: each link into any of `paths`, `target` exactly as
  written, leaving out links from pages in `paths`.
- `wiki.history { slug | path, draft? }` — a page's log with diffs, in the
  draft when `draft` is set.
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
