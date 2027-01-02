# plugins / wiki

Part of [plugin context pages](../index.md). The wiki plugin serves GLFM
markdown pages and [decks of slides](#decks-of-slides) to garnish's wiki viewer. It reads page bodies from the file
store or through the [git](../git/git.md) plugin over HTTP, derives the sidebar
hierarchy from YAML front matter and directory structure, and serves page
content on demand.

Pages are kept in memory: fully built on startup, then reloaded incrementally
on backend change events (and on `wiki.refresh`), re-downloading only the files
that actually changed. A draft's pages (`wiki.tree` and `wiki.draft.pages` with a
draft) are its own listing with the text of every file that is the same as a
published one taken from memory, so they cost one listing and a read per page
that differs, at most eight at a time. The plugin owns four tables, `WikiSignatures` for
[electronic signatures](#electronic-signatures), `WikiSchedules` for
[publishing at a set time](#publishing-at-a-set-time), `WikiSearchFeedback` for
[what a search lacks](#search-for-a-screen) and `WikiTranslations` for
[translations](#translations); until an operator applies them, the first three are
unavailable, what a translation was made from is forgotten with a restart, and
everything else works. This
is the composition pattern the plugin model exists for: the wiki plugin
owns presentation (tree derivation, page serving) and reaches another
plugin for storage, with the server authenticating the hop.

## Handlers

- `wiki.tree { draft?, include_hidden?, lang?, files?, data? }` — `{ nodes, root?, lang?,
  languages?, data? }`, the sidebar node list and the root folder page; in a wiki with
  languages it is [one language's](#languages). A page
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
  file: front matter is written back byte for byte. A node is `{ slug, title,
  weight?, hidden?, collapsed?, children?, folder?, page?, shadowed_page?, guide?,
  unlisted? }`. `folder` is the path of a folder node (`guides`) and `page` that of its
  own page (`guides/_index.md`), absent on a folder without one and on other pages. The
  last two are for [guide files](#guide-files), which make the menu where there are any. A folder's page is its `_index.md`, else its
  `index.md`; with both, `index.md` is in no node and the folder's node says so
  in `shadowed_page` (it stays readable through `wiki.page`). `root` is the same
  shape for the root folder page, with no children. It is beside `nodes`, never
  one of them, and is absent when there is no such page or when it is hidden
  outside the editor view; a hidden root page hides nothing else. With `data: true`
  the answer's `data` are the paths of the [data files](#data-files), sorted, whatever
  the language and the menu; it is absent when there are none.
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
- `wiki.page { slug | path | link, from?, draft?, version? }` — (`path` may be a
  [data file's](#data-files)) `title`, `path`, and three
  views of the file: `body` (the page without front matter), `source` (the
  whole file exactly as stored: BOM, front matter, line endings) and
  `front_matter` (the raw block, `---` delimiters included, or `""`). It also
  answers `version` (the git blob id of `source`'s bytes: send it back as
  `base_version` on a save) and `head` (the commit it was read at), plus `owner`, `doc_version` (the page's
  own `version` key, as written) and `hidden`. A page is
  named by `path` (`guides/setup.md`) or `slug` (the path without `.md`; a
  [deck](#decks-of-slides)'s is its whole path). With
  `draft` set the file is read from that draft, so a page that exists only in
  the draft is found. With `version` it serves that exact blob (the base of a
  three-way merge); `path` or `slug` then only label the answer. With `link` it
  is the page that link leads to when it is written in the page `from` (a path;
  empty for the root), by the rule `broken_link` checks, so a client can open a
  link its own lookup does not find: another language's page, or one whose file
  name ends in its language. The answer's `path` says which page that is; for an
  address that a [redirect](#redirects) leads out of these pages the whole answer is
  `{ moved: "#/…" }`, the application's address to go to. A page that
  does not exist is refused with code `NOT_FOUND` (see
  [Missing pages](#missing-pages)).
- `wiki.save_many { draft?, draft_name?, message, expect_head?, files, deletes? }`
  — one atomic save of several pages through `git.commit`: one lock, one
  commit, one push, or nothing. Each `files` entry is `{ path | slug, body |
  source, remove_front_matter?, base_version? }` and each `deletes` entry is
  `{ path | slug, base_version? }`. `base_version` is the `version` the editor
  read: `""` means the page must not exist (a create), and a missing one is not
  checked (a page that does not exist is then refused). `message` is required.
  With no `draft` the commit starts a new draft named after `draft_name`, else
  the message; with `draft` it lands in that draft, optionally only if the draft
  is still at `expect_head`. Every save is validated first (see "Enforcement"
  below). The answer is always a success with a `status`: `saved` (`draft`,
  `commit`, `created`, `pushed`, `versions` mapping each touched path to its
  new version, `""` for a delete, plus `diagnostics` and `counts`: the findings
  left in the pages the change touched), `invalid` (`head`, `new_errors`: the
  errors the change would cause, each with its `path`, plus `diagnostics` and
  `counts`; nothing written), `stale` (`stale: [{path, base_version,
  current_version}]`, nothing written) or `moved` (`head`, nothing written). A
  plugin error cannot carry data, so refusals the caller can act on are
  statuses. Malformed requests, the same path twice, and the front-matter
  guards below are errors.
  A `files` entry may also carry `review` (with `review_version?`), the page's
  comments and suggestions under the rules of `wiki.review.write`, and
  `moved_from`, the page this one was until now, which must be among `deletes`
  and whose review comes along. `saved` then has `reviews: { <path>: { version,
  review, people? } }`, or `review_error` when the pages are saved and their reviews are
  not (see [Reviews in a save](#reviews-in-a-save)). `path` may be a
  [data file's](#data-files), sent as `source`.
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
  refused for staleness. A save that would add a new error is refused the same
  way: a `NOT_ALLOWED` error naming the count and the first few errors, with
  nothing written, so a client that reads only errors never marks it saved.
- `wiki.page_path { folder?, title, folder_page?, deck?, draft? }` — `{ path, slug }`,
  the file a new page gets: the title's slug plus `.md` in `folder`, or with
  `folder_page` the folder `<folder>/<slug>/_index.md`; with `deck` both end in `.ss`.
  The slug lower-cases the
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
  - `broken_link` (error: the target names no page or file, and no
    [redirect](#redirects) leads to one; relative, root-relative, slug, `_index`/`index` folder and percent-encoded forms
    resolve, and in a wiki with languages the rules of
    [Languages](#languages); external schemes and code are skipped), `broken_anchor` (error: no
    heading of the target page has that anchor, by glimmer's package `anchors`, which
    the editor, the PDF and search use too) and `empty_link` (warning).
  - `translation_differs` (warning, anchor kind `file`): a page in another
    language that is not built as the default language's is: other blocks, or
    other items, columns, links or images in one. One finding, at the first
    place. It tells who corrects a translation by hand that something was left
    out; [wiki.translations](#translations) says which are out of date.
  - `broken_image` (error, anchor kind `image`): an image address that names no
    file of the draft or trunk. It is a file path: relative to the page's own
    folder (a folder page's too), or from the root when it starts with `/`;
    `/images/x` also leads to `static/images/x`; query, fragment and percent
    encoding are ignored. `icon:` and every other scheme, `data:`, `http(s):`,
    `//host`, `#anchor` and empty addresses are left alone. Fixes (at most
    three): a case-only correction, `/images/...` for a shared image the page
    reached by the wrong path, then files of the same name, nearest first.
    Adding or removing an image re-checks the pages that use it.
  - `outside_image` (error, anchor kind `image`): a picture or an embed from a host
    that `WIKI_IMAGE_HOSTS` does not name (`*`, the default, is any host, `-` none; a
    host stands for its subdomains too). Nothing is fetched to find out.
  - `inline_image` (error, always new): a picture a change puts into the text itself,
    as a `data:` address, with `WIKI_INLINE_IMAGES = refuse`. It is a rule about a
    change: a picture any page has in its text already is never reported, so such a page
    can be edited, moved, split and translated. The anchor's target is the start of the
    address and `…`.
  - `unknown_icon` (error, anchor kind `image`): `icon:name` with a name that no icon
    has, with up to three fixes that keep the query. The names are glimmer's built-in
    icons and the keys of the JSON object in `WIKI_ICONS_FILE`. Without that file a name
    in a set (`icon:set/name`) is not checked.
  - `hidden_html` and `stray_backslash` (warnings, anchor kind `text`, `target` the tag
    or the `\`): a tag no page shows, and a paragraph that ends in a `\`. They are the
    editor's own format rules, for files that come by git; a client whose editor runs
    them leaves these out.
  - `conflict_markers` (error, anchor kind `file`): lines git leaves where it could not
    merge (`<<<<<<<`, `=======`, `>>>>>>>`), outside code. The anchor's `target` is the
    whole block.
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

  - `guide_…` (errors, whole file with `line`): a line of a [guide file](#editing-a-guide)
    that means nothing or leads nowhere. Guides are among the answer's files when the
    change holds them or gives them a new error.
  - `signed_changed` (error, anchor key `signed`, always new): an overlay page
    whose `signed:` key is not the one the page has (see
    [Electronic signatures](#the-signed-block)). It is a rule about a change, so it
    is reported for overlay files only. A missing signature is never a finding: it
    is a status of the draft, not an error in the text.

  Fixes are offered only when unambiguous. `new` is true on the errors the
  change causes: the same (path, code, key, target) counted before and after,
  the extra ones, latest first, are new; so errors already in a page are not
  new, and the inbound links and images a delete breaks are, in the pages that
  hold them. Warnings are never new. Scope `change` (default) reports the
  overlay files and the pages linking to, or showing, any changed path, against
  the draft's head: the check every save runs. Scope `draft` reports what
  publishing would produce, the check the publish gate runs: trunk with the
  draft's own changes since it was cut (`git.changes`) and then the overlay,
  against trunk, over the paths the draft and the overlay change. Pages trunk
  gained after the draft was cut stay in, so they are not read as the draft
  deleting them. A file both sides changed is checked as the draft has it.
  Needs the git backend.
- `wiki.problems { draft?, severity? }`: every finding in the wiki, or in a draft,
  whoever caused it: `{ head, files: [{path, findings}], counts }`, the pages that have
  findings only, by path. `severity: "error"` leaves the warnings out of `files`; `counts`
  has them all the same. `new` is false throughout. Editors and publishers only. A commit
  is checked once. With `{ rows: true, warnings?, offset?, limit? }` it answers for the
  plugin's own page instead: `{ note, listed, warnings, rows, total }`, the rows ready to
  show (`plugin.Rows`), the pages of the window with their findings below them and in each
  record the `href` of the page.
- `wiki.inbound { draft?, paths: [path] }` — `{ links: [{from, to, target,
  occurrence, line, text}] }`: each link into any of `paths`, `target` exactly as
  written, leaving out links from pages in `paths`.
- `wiki.history { slug | path, draft?, limit? }` — `{ history: [{ sha, date, message,
  author, authors, version, before, diff, doc_version, pdf }], more, archived }`: the
  versions a page has had, newest first, in the draft when `draft` is set.
  - A publish is **one** version, with the message it was published with, however many
    saves the draft had: `author` is who published it and `authors` are those who wrote
    it. In a draft its own saves come first, one by one. `limit` is 25 unless it is
    sent, at most 100; `more` says that there are older ones.
  - `version` is the file's version from then on: `wiki.page { version }` opens it and
    `wiki.history.restore` puts it back. It is `""` where the page was deleted, as
    `before`, the version until then, is where it was new.
  - `doc_version` is the `version` of the front matter then, and `pdf` the name of that
    version's PDF in the archive: the one made from that very text, else one of the same
    `doc_version`. Both are `""` when there is none, and for a page that has neither a
    version now nor a PDF in the archive.
  - `archived` lists all the PDFs the archive holds of the page.
  With `{ path, rows: true, offset?, limit?, zone? }` it answers for the plugin's own page
  instead: `{ note, rows, total }`, the versions and the PDFs from before the wiki, newest first,
  each with what may be done with it (`can_open`, `can_save`, `can_restore`). `zone` is the name of
  the person's time zone, such as `Europe/Paris`, for the times in the rows; UTC without it.
- `wiki.history.restore { slug | path, version, draft? }` — `wiki.save_many`'s answer, or
  `{ status: "unchanged", draft }` when the page is like that already (editors). The page
  as it was at `version` is saved to the draft, or to a new one named after it. A page that
  is gone comes back. Unlike a save, it goes through **with the errors that text has**, such
  as a link to a page that has moved since: `counts` has them, and the publish gate holds
  them. The page keeps the [`signed:` key](#the-signed-block) it has now, because nobody
  has approved this change.
- `wiki.drafts.list { mine? }` — `{ drafts: [{ id, name, creator, creator_name,
  assignee, assignee_name, created, updated, head, pages, errors, pushed, signatures, review, error? }] }`, sorted by id.
  `errors` is the number of new errors the publish gate would refuse the draft
  for: it comes from the same check (scope `draft`) the gate runs, cached per
  draft by its `(head, trunk)` pair, so the list and the gate cannot disagree
  and an unchanged draft costs no validation. A trunk move invalidates every
  row, so the first list after a publish validates every draft once. A draft
  that cannot be read or checked still has its row, with the reason in
  `error` and `errors` is `null` (not 0, which means checked and clean); one
  broken draft never fails the list. `creator_name` and `assignee_name` are what
  to show: the [display name](#the-names-of-people), else what `creator` and
  `assignee` hold. `pushed` is false while the
  draft's newest commit is not yet on origin. `mine` keeps drafts whose
  creator or assignee is the caller (email, else user id; case-insensitive).
  Readers can list. `review` is `{ comments_open, suggestions, unreadable? }`: the
  open comment threads on the draft's pages, the pending suggestions, and how many
  pages' reviews cannot be read; `null` when none could be. It is cached by the
  version of the draft's details. `signatures` is `{ needed, waiting, people, any_of? }`: whether a
  page needs signatures, whether the draft waits for any, how many different people
  still have to sign (0 while waiting when who must sign cannot be read, or only
  `any_of` is short), and how many pages wait for one signature from a published
  page's signers, any of whom will do; `null` when it could not be read. Who must sign what is cached with `errors`, and each
  draft's request by the version of its details. Who has signed is read every time,
  in one query for all the drafts listed.
- `wiki.draft.details { draft }` — the draft's row plus `comments` (`[{at,
  author, author_name, text}]`, oldest first), `comments_text` (the thread as one text
  block with those names, for views; a mention, `[@Name](user:<id>)` in `text` as in a
  ticket's comments, is just the name there), `changes` (`[{path, status, version, old_version}]`, `A`, `M` or `D`, with the
  file's version in the draft and the one the draft started from, whose texts
  `wiki.page { path, version, draft }` answers), `review_pages` (`[{path,
  comments_open, suggestions, unreadable?}]`, the pages `review` counts) and
  `diagnostics` (the files of the scope-`draft` check, as `wiki.validate`
  answers them). The check runs fresh, never from the cache. When the draft
  cannot be read or checked, `errors` is `null` and `error` says why.
- `wiki.draft.assign { draft, assignee }` — `{ ok: true }`; an empty assignee
  unassigns. It rewrites `draft.json` on the details branch, checked against
  the details version it read; if the details moved meanwhile it reads again
  and tries once more, then answers an error.
- `wiki.draft.rename { draft, name }` — `{ ok: true, name }`. Only the name people see
  changes, in `draft.json` as with `wiki.draft.assign`: the draft's id stays, and with
  it every link, open editor, comment, signature and request. Refused are a name
  without a letter or digit, one longer than 100 characters or with a line break, and
  one another draft goes by.
- `wiki.people { query? }` — `{ people: [{ id, name, email }] }`, by name, at most 50:
  who a draft can be assigned to or a comment can mention, whose name or address holds
  `query`. They are the people who may read this repository's pages (`canPerform` with
  `user`, and with the repository's group); it tells of nobody else on the server.
  Editors hold it and readers do not.
- `wiki.draft.create { name }` — `{ id, name }`: an empty draft, made by a
  `git.commit` with `allow_empty` carrying the caller, so they are recorded as
  its creator (and can discard it) before anything is saved.
- `wiki.draft.comments { draft }`, `wiki.draft.comment { draft, comment }` —
  the thread and one more line on it. Comments live on the draft's **details
  branch** (`comments.jsonl`), never in the draft, so they cannot reach trunk;
  a comment is an append made under the git plugin's lock, so two people
  commenting at once both land. Each comment answers `at`, `author`, `author_name` and `text`
  (and `datetime` and `comment`, the names older clients read).
- `wiki.review.read { draft, path }` — `{ version, review, people? }`: the comments on a
  page's text and its pending suggested edits, `version: ""` and an empty review
  when there are none. `people` has [the names](#the-names-of-people) of those in it. See [Comments and suggested edits](#comments-and-suggested-edits).
- `wiki.review.comment { draft, path, review, review_version? }` — `{ version,
  review, people? }`, the merged result: change the comments, and nothing of a suggestion.
- `wiki.review.write { draft, path, review, review_version?, moved_from? }` —
  editors: the same for comments and suggestions.
- **Legacy comments.** Comments written before details existed are a file in
  the draft, `_drafts/<id>/comments.json`. They still show in the thread. The
  first `wiki.save_many` (or `wiki.save`) on that draft, and a publish, merge
  them into the details branch and remove the file: a save in its own commit,
  a publish in a commit of its own before validating. The merge writes the
  details first, appending only the comments the details lack with the details
  version as `base`, so it is a compare-and-swap that starts again if anyone
  wrote in between, and every byte already in `comments.jsonl` is kept (a
  line that is not a comment too; a missing final newline is added first); the removal checks that
  the file is the version that was merged, and a file that changed or is
  already gone makes the save start over. So two people acting at once lose and
  double nothing. A draft holding only that file publishes; a draft that still
  adds any other path under `_drafts/` is refused (`NOT_ALLOWED`).
- `wiki.draft.publish { draft, message?, statuses?, minor_correction?, skip_change_logs? }` —
  publishers only (see "Who can publish"). The publish gate refuses a draft with a
  [pending suggestion](#publishing-with-suggestions). It validates the draft at
  its head with scope `draft` and refuses when publishing would add any new error,
  or when it changes files outside the [content folder](#the-content-folder),
  then when a page lacks signatures it needs (see
  [Publishing signed pages](#publishing-signed-pages)). Otherwise it calls `git.publish` pinned to the draft and trunk commits it validated
  (`expect_head`, `expect_trunk`), so no later save or publish slips in;
  when trunk moved in between it validates again, three passes in all. A
  landed publish answers `{ ok: true, status: "published", draft, commit }`,
  the plugin reloads, and the git plugin's `git.changed` triggers a second,
  harmless reload; the draft and its details are deleted. With `statuses:
  true` every refusal is data: `invalid` (`new_errors`, `diagnostics`,
  `counts`), `unsigned` (`unsigned: [{path, reason, message, missing,
  any_of?, correction?}]`; `any_of` are people of whom one still has to sign),
  `unresolved` (`suggestions: [{path, count, unreadable?}]`, `message`), `change_log`
  (`change_logs`, `message`: see [A guide's change log](#a-guides-change-log)), `moved` (`head`: a save landed after validation; review it and
  publish again), `trunk_moved` (`trunk`) or `conflict` (`trunk`, `files:
  [{path, base_version, draft_version, trunk_version}]`, each version readable
  with `wiki.page {version}`, so a client resolves the conflict in the draft
  without another round trip). Without `statuses` each refusal is an error
  naming what to fix (an invalid, unsigned or unresolved draft is `NOT_ALLOWED`). A push that
  did not land is an error. On every refusal the draft is kept and the published
  pages unchanged; the gate may have merged the published changes into the draft,
  or written `signed:` keys there.
- `wiki.draft.publish_check { draft }` — what to know before publishing: `{ draft,
  head, trunk, behind, new_errors, suggestions, unsigned, minor_correction,
  comments_open, stale_translations: [{path, lang, lang_name, of}], change_logs?,
  schedule?, can_schedule }`. `new_errors`, `suggestions`, `unsigned` and
  `change_logs` ([a guide's change log](#a-guides-change-log)) are what
  `wiki.draft.publish` would refuse now; `minor_correction` says whether publishing
  with it would pass the unsigned pages. `comments_open` threads go with the draft, and
  `stale_translations` are the pages in other languages that stay as they are although
  the draft changes the page they translate; neither stops anything. `behind`:
  something was published since the draft began, which publishing merges first, so it
  may still refuse for more. Writes nothing. With `rows: true` it answers in words, for
  [the question before a publish](#the-question-before-a-publish).
- `wiki.draft.schedule { draft, publish_at, head?, message?, minor_correction?, skip_change_logs? }` —
  publishers only: publish the draft at a set time; see
  [Publishing at a set time](#publishing-at-a-set-time).
- `wiki.draft.unschedule { draft }` — editors: `{ ok: true, cancelled }`. It also clears
  a failed schedule away.
- `wiki.draft.sync { draft, head?, trunk?, choices? }` — editors: bring what was
  published since into the draft, as one merge commit; see
  [Bringing in published changes](#bringing-in-published-changes).
- `wiki.draft.revert { draft, paths, head? }` — editors: take the draft's changes to
  those files back, in one commit: `{ status: "reverted", draft, head, versions }`, or
  `moved` (`head`) when `head` was sent and is not the draft's commit. A changed or
  deleted file is again as it was published when the draft began or last took published
  changes in, so it is none of the draft's changes any more; one the draft added is
  gone. A page that comes back has its comments again. Not validated: an error that
  comes back stops the publish. A path the draft does not change is an error.
- `wiki.draft.discard { draft }` — `{ ok: true }`: discard a draft the caller
  created (the `creator` the git plugin recorded in the draft's details,
  matched to the caller's email, case-insensitively). Another person's draft,
  or one with no recorded creator, is `NOT_ALLOWED`. Asking for confirmation is
  the client's job.
- `wiki.draft.discard_any { draft }` — publishers only: discard anyone's draft.
- `wiki.languages { slug | path, draft? }` — `{ path, lang, languages: [{ code, path,
  older? }] }`: the languages a page is in and where, the default language's first, and
  the one of the page itself. A translation is `older` when it has not changed since the
  default language's page did, by their commits' times; it costs one `git.log` per
  version of a file, and is absent when the history cannot be read. Both are empty for a
  page that belongs to no one language. See [Languages](#languages).
- `wiki.translations { draft?, changed? }` (editors) — `{ draft, languages: [{ code,
  name, folder, guidance, has_guidance, pages, missing, stale, failed }], pages: [{ path,
  translations: { code: { path, state, error? } } }], extra: [{ code, path }], model }`:
  how the wiki's translations stand, or a draft's. See [Translations](#translations).
  With `rows: "files" | "languages"` and `find?` it is a list of
  [the languages page](#the-languages-page).
- `wiki.translation.confirm { draft?, paths }` (editors) — `{ confirmed }`: the caller
  has read these translations and found that they say what their pages say.
- `wiki.translation.guidance { lang, draft? }` (editors) — `{ draft, path, created }`:
  add a form for a language's guidance to a draft.
- `wiki.translate { draft?, pages? | folder? | changed?, languages?, only? }` (editors) —
  a job: `{ id, draft, by, state, total, done, now, saved, unchanged, failed, review,
  stopped, message }`. See [Translating](#translating).
- `wiki.translate.status { job? | draft? }` (editors) — `{ jobs: [job] }`, oldest first;
  a job is kept for an hour after its end. With `rows: true` it is a list of
  [the languages page](#the-languages-page).
- `wiki.translate.cancel { job }` (editors) — the job. One that is over stays as it is, and
  is put away from that page when the person who started it asks.
- `wiki.pdf { path | folder | guide, group_id?, draft?, exclude?, lang?, archived? }`
  — `{ file_id, url, expires_at, name, pages, bytes, partial, left_out }`: a
  page, a folder or a guide as a PDF. `url` reads it for 5 minutes and needs no
  sign-in and no grant on Files, under the same rules as
  [the links to images](#images-without-a-grant-on-files). The file is kept in
  `.wiki-pdf` of `group_id`, which the caller must be in, by default of the group
  their images go to (their billing group, else the first of their groups). The
  same document is drawn once. A caller in no group gets an error, for there is
  nowhere to keep it. `guide` is a page whose text is a guide, or a
  [guide file](#guide-files), then of the language `lang`. `exclude` leaves out what
  the outline names by `path`, and needs `partial: true` on the page, or on the own page
  of the guide or folder. A partial document says on its cover when it was made. A page
  that a guide names twice prints once, and the contents list every section and page.
  A published page whose text has a PDF in the archive is answered with that file,
  and `archived` names one from the page's `wiki.history`. `file_id` is for
  clients whose people have `read files`.
- `wiki.pdf.outline { path | folder | guide, draft?, lang?, exclude? }` — `{ title,
  partial_allowed, entries: [{level, title, path}], stranded: [{path, title, text,
  left_out, left_title}] }`: what would be printed. An entry's `path` is a page, or `#`
  and a section's name; the own page of a section follows it as an entry. Of a page the
  entries are its headings to the third level, by `#` and their id. `stranded` are the
  links that `exclude` would leave without a target: they print as plain text, and a
  client can ask first. With `rows` it answers for [the print page](#the-print-page).
- `wiki.guides { draft?, lang? }` — `{ folder, guides: [{path, title, page?, problems}] }`:
  the [guide files](#guide-files) by title, with how many lines of each need a look: the
  errors, and the pages that a language does not have. `folder` is where most of them
  are, for a new one. With `rows: true` it is the list of [the guides page](#the-guides-page).
- `wiki.guide.create { draft, title }` (editors) — `{ draft, path }`: an empty guide in that
  folder, and its own page, named after the title, with the caller as its owner.
- `wiki.guide { path, draft?, lang?, source? }` — `{ path, title, page, page_exists,
  source?, version?, head?, lines: [{line, path, kind, intro?, title, file?, missing?}],
  problems: [{line, code, message}] }`: a guide file, and what each line that names a file
  leads to. `kind` is `page` or `guide`, `path` is as written, `file` is absent when it
  leads nowhere, and `missing` are the languages without the page. `page` is the guide's
  own page, or where it would be. With `source` it is that text as the guide at `path`,
  which need not exist, and the answer has no `source`, `version` and `head`.
- `wiki.can_publish {}` — publishers only: `{ publisher: true }`. The caller's
  identity carries no roles, so a client probes this handler once; the
  server's refusal means "not a publisher" (hide Publish, offer only discard
  of one's own drafts).
- `wiki.improve { text }` — `{ text }`, and `wiki.autolink { text, path, draft? }` —
  `{ text, links }`: [another version of a text](#help-with-writing), for an editor to
  accept or reject. Neither writes anything.
- `wiki.access {}` — `{ read, edit, publish, improve }` for the caller, so a client can
  choose a read-only mode without probing. `read`, `edit` and `publish` are the
  server's [`canPerform`](../../permissions-and-scoping.md) answers for invoking
  `wiki.page`, `wiki.save_many` and `wiki.draft.publish`, asked with the
  caller's [delegated token](../../plugins.md#acting-as-the-caller): the same
  decision the server makes before relaying a call, and no grant of the
  plugin's own. `edit` is also false on a store with no `commit` capability, and
  `publish` on one with no `publish` capability. `improve` is whether they may use
  `wiki.improve` and the chat plugin's models, and it is switched on; whether there is a
  model is in `chat.models`' answer. A request with no caller token
  (a plugin or the operator token) is `NOT_ALLOWED`, and a failed question is
  an error, never a guess. It is advice for the client only: every handler
  keeps its own grant.
- `wiki.signatures.state { draft }` — `{ available, message?, draft, head,
  requested, requested_by?, requested_at?, satisfied, can_sign, cannot_sign?, last_title,
  pages, minor_correction, status_text, signers_text, signed_text,
  waiting_text }` (the `*_text` fields are for
  [the signatures view](#the-signatures-view)). Each page is `{ path, change (A | M | D | image), requirement (required |
  unknown | none), why?, signers, any_of?, fingerprint, problem?, signed, missing,
  missing_any_of?, stale, satisfied, can_sign, minor_correction? }`. `signers` must
  all sign, and `missing` are those who have not. `any_of` are the published page's
  signers when one of them has to sign as well (see
  [Losing a signer](#losing-a-signer-or-a-page)), and `missing_any_of` repeats them
  until one has; nobody is in both lists. `signed` are the signatures that count and `stale` the
  ones that no longer do, each `{ id, email, name, title, meaning, at,
  fingerprint, reason? }` with `reason` one of `page_changed`, `withdrawn` or
  `no_longer_required`. `can_sign` is about the caller. `cannot_sign`, `{ reason:
  "no_name", message, pages }`, is there when the caller's account has no name, which
  a signature needs: `can_sign` is then false everywhere, and `pages` are the paths
  it would be true for. Test `reason`, and say so before the person signs in again.
  `last_title` is the title
  they last signed with, to prefill the next one. `minor_correction`, for the
  draft and for each page short of signatures, is `{ possible, why?, reasons?:
  [{ code, message }] }`: whether `wiki.draft.publish { minor_correction: true }`
  would accept it, and if not why. Pages that need nobody are left out.
- `wiki.signatures.request { draft }` — editors: open the draft for signing and
  email the people it waits for. `{ draft, requested: true, requested_by,
  requested_at, missing, any_of?: [{ path, any_of }], emails: [{ email, status: sent
  | failed | recent, error? }] }`. The whole of an `any_of` group is emailed, and
  told that one signature is enough.
- `wiki.signatures.unrequest { draft }` — editors: `{ draft, requested: false }`.
  Nobody can sign until signatures are asked for again; the ones given stay.
- `wiki.signatures.history { path }` — `{ available, message?, rows, truncated }`,
  plus the view's `*_text` fields:
  everything recorded about a page in every draft, newest first, at most 500
  rows. A renamed page has its earlier rows under its old path, and a deleted one
  keeps them: `deletion: true` marks the rows about deleting it. `recorded: false`
  marks a row left by a failure part way through a batch; it never counted.
- `wiki.sign { draft, title, pages: [{ path, fingerprint }] }` — the caller
  approves those pages, or the deletion of those the draft deletes. Needs a [fresh sign-in](../../auth-and-identity.md#fresh-sign-in-the-signing-proof).
  An account without a name is `NOT_ALLOWED`. A call without a proof is told so
  instead of `FRESH_SIGN_IN_REQUIRED`, so no proof is spent on it; with a proof it
  is too late, because omni uses a proof up before the plugin sees the call.
  `{ status: "signed", draft, head, moved?, pages: [{ path, fingerprint, id, at,
  already?, counts }] }`, or with nothing recorded `{ status, draft, head, pages:
  [{ path, fingerprint, reason, message }] }` listing the pages that failed.
  `reason` is `changed` (with the fingerprint the page has now), `not_required`,
  `not_requested` or `undetermined`; `status` is `changed` when any page changed,
  else the first page's reason.
- `wiki.sign.withdraw { draft, page, reason? }` — `{ status: "withdrawn", draft,
  page, already? }`: the caller takes back their own signature.
- `wiki.data.read { path | link, from?, draft? }` — `{ path, name, file_id, url,
  expires_at }` or `{ path, missing: true }`: a short link to a [data file or an
  attachment](#data-files), from the default branch or the draft named by `draft`, for a reader who follows a link
  to it. `link` and `from` are resolved as `wiki.page` resolves them. A GET of `url`, with
  no credential, answers the bytes until `expires_at`. Any other kind of file is refused.
  Requires the git backend. Every wiki role may call it.
- `wiki.image.read { slug, ref, draft? }` — `{ path, file_id, url, expires_at }` or
  `{ path, missing: true }`: a short link to a page image, from the default branch
  or the draft named by `draft`. A GET of `url`, with no credential, answers the
  bytes until `expires_at`. The page's file path is its
  slug plus `.md`, so no page lookup is needed and a page that exists only in
  a draft still resolves its images. `ref` is the markdown image reference
  (`images/x.png` resolves beside the page, e.g. `dept/images/x.png` for
  `dept/page`; `/images/x.png` resolves under `static/images/`) and only
  references `images.ResolveRef` accepts are exported, so no other repository
  file is served. No image byte crosses the plugin channel: the git plugin's
  `git.export` copies the file into Files storage. `file_id` is that copy, for
  clients from before `url`, whose people read it with a `read files` grant of
  their own. For them it goes to the caller's billing group when it has one, else
  the first of its groups in sorted order; repeated reads reuse it. See
  [Images without a grant on Files](#images-without-a-grant-on-files). Requires the
  git backend. Every wiki role may call it.
- `wiki.image.upload { name, type, size }` — editors: `{ upload, url, method,
  headers: [{ name, value }], expires_at }`, a link to upload one image to. `name` is
  a plain file name, `type` its media type and `size` its exact size in bytes. Send
  the bytes to `url` with `method` (`PUT`) and `headers` before `expires_at`, then
  call `wiki.image.save` with `upload` within the hour. PNG, JPEG, GIF, WebP and
  BMP, up to 25 MiB, each under its own type and extension; anything else is
  `NOT_ALLOWED` and nothing is made. [SVG is left out](#images-without-a-grant-on-files).
- `wiki.image.save { slug, ref, upload | file_id, draft? }` —
  `{ draft, path, ref, written }`: commit an uploaded image into the draft,
  numbering the name on a clash. Send exactly one of `upload`, the text
  `wiki.image.upload` answered this caller, and `file_id`, a confirmed Files upload
  the caller may read with their own grants (older clients). No image byte
  crosses the plugin channel, because the git plugin pulls them from the blob store
  itself. `ref` is the markdown reference the page will use and must name a file
  directly under `images/` or `/images/`: `images/x.png` lands beside the page (e.g.
  `dept/images/x.png` for `dept/page`), `/images/x.png` lands in the shared
  `static/images/`. The bytes are checked here, whatever was declared: at most
  25 MiB, and an image of the type `ref`'s extension names. The page must exist in
  `draft`, or in the default branch without one (`NOT_FOUND`), so a page that is
  only in the draft can have images. An upload that is somebody else's, too old or
  not there yet is `NOT_ALLOWED`: upload the image again. A name already holding the
  same bytes is reused, not written again (`written` false); a name holding other
  bytes is saved as `<stem>_1<ext>`, then `_2`, …, and the answer's `ref` is the
  request's prefix plus the name that landed, so the page links to the file
  actually saved. Each image is its own commit (`Add image <path>`). The
  answer's `draft` is the worktree the image landed in, forked off the
  default branch when the request had none; the page save rides it. Images
  are not pages, so nothing reloads. Requires the git backend.
- `wiki.image.import { slug, ref, url, draft? }` — editors: `wiki.image.save` for a
  picture of another site, which a page pasted from elsewhere brings along and which
  a browser may not read. The server gets `url` as anybody would see it, with no
  cookies, and commits it like an upload of the caller's. `ref` has no extension,
  since the picture's type is told by its content. The server connects to public
  addresses only: each connection, also after a redirect, is checked by the numeric
  address it goes to. What it cannot reach within 15 seconds, what asks for a sign-in
  and what is no PNG, JPEG, GIF, WebP or BMP up to 25 MiB is `NOT_ALLOWED` with the
  reason, and nothing is made. For the operator: these requests leave from the host
  the plugin runs on, at an editor's wish, and use no proxy. There is no setting; a
  host that must not make them is kept from it by its firewall, and only this
  handler then fails.
- `wiki.refresh {}` — rebuild from the backend now.
- `wiki.reindex {}` → `{ ok, pages }` — send every published page to the search index again, and
  take out what it holds of pages that are gone. For an index that is not what it should be: a
  reload sends only what changed since the plugin started. Publishers.

## Decks of slides

A `.ss` file is a page too: a deck in SlideScript, the format of glimmer's
`slidescript` package, which is the only reader of it here. Its first YAML block
is its front matter, so `title`, `description`, `weight`, `hidden` and `owner`
mean what they mean in a page. What is different:

- **Slug.** A deck's slug is its whole path: `talks/tour.ss`, and the node of a
  menu has that slug. A client knows a deck by it.
- **Addresses.** `/talks/tour`, `/talks/tour/` and `/talks/tour.ss` lead to
  `talks/tour.ss`, after every markdown form, so `talks/tour.md` beside it wins the
  first two. `/talks/tour.ss#slide-2` is its second slide; slide anchors are not
  checked. `wiki.page_path` gives no page or deck a name the other has.
- **Folder page.** `_index.ss` is the page of a folder with neither `_index.md` nor
  `index.md`; with one of them it is named in `shadowed_page`.
- **`wiki.page`** answers the deck's settings as `front_matter` and its slides as
  `body`; `source` is the text to draw or edit. A `body` save keeps the settings, and
  its body may start with the settings of the first slide.
- **Checks.** The links and images of every part of a slide, and the pictures behind
  slides (`background`, when it is not a colour), are checked as a page's, with their
  line and column in the file; `occurrence` counts over the whole deck, backgrounds
  among the images. `not_a_deck` (error, anchor kind `file`) is a file that does not
  start with a deck's settings, and `deck_markup` (warning, `file`) a part that is not
  shown as meant. The front-matter schema, `#anchor` and printable-character rules are
  for markdown.
- **PDF.** `wiki.pdf` with a deck's `path` has a 16:9 sheet for each slide, every
  callout shown, and nothing else on it. The menu of a guide has its decks; the PDF
  of a guide or a folder, and its outline, leave them out.
- **Search** gets the whole file, as source type `slides`: a hit is a slide.
- A deck is not signed and has no PDF in the archive. The languages of a page
  (`wiki.languages`) and endings in file names are for markdown; in a language folder a
  deck is a page of that language.

## Data files

A `.json`, `.yaml`, `.yml`, `.csv` or `.txt` file beside the pages is a data file: a
table of values, a sample configuration. Pages link to it as to a page, and the link
check covers it.

- `wiki.tree { data: true }` lists them, `wiki.page { path }` answers one (`source` and
  `body` are both the whole file, `front_matter` is `""` and `title` is the file's name),
  `wiki.history { path }` its log and `wiki.data.read` a link to download it.
- `wiki.save_many` writes, deletes and moves them in the same commit as pages, with the
  same `base_version`, draft and event. Send `source`, which may be empty and is written
  as it is: `body`, `remove_front_matter` and `review` are errors, and so is a
  `moved_from` between a page and a data file. `wiki.save` is for pages only.
- They have no front matter: a YAML file that starts with `---` is read and written whole.
- A `.json` file that is not JSON is an error with the code `invalid_json` on that file,
  at its `line` and `column`. As with a page's errors, a save or publish that causes it
  is refused, and one that finds it there is not. An empty file is no error.
- The file's name decides, in any case. A path with a file or folder whose name starts
  with a dot, or in `static`, `pdf` or `_drafts` at the root, is refused and not listed:
  those are the repository's. A file over 1 MiB is not saved or opened as text, and one
  that is not UTF-8 is not opened; both can be downloaded.

A page can also link to a file that is no text, an **attachment**: `.pdf`, `.doc`,
`.docx`, `.xls`, `.xlsx`, `.ppt`, `.pptx`, `.odt`, `.ods`, `.odp`, `.rtf`, `.png`, `.jpg`,
`.jpeg`, `.gif`, `.webp`, `.bmp`, `.svg`, `.mp3`, `.mp4` or `.zip`, in the same places as a data
file. `wiki.data.read` answers a link to download it, and that is all: it is in no listing
and is not opened, saved or moved. Files of any other kind are not given out, so a
repository that holds more than its wiki shows readers no more than that.

The roles are those of pages: who may read pages reads and downloads data files, and who
may save pages saves them.

## Images without a grant on Files

No wiki role has a grant on `files`, and none is needed. The plugin makes the Files
rows with its own key and hands out links.

| Who | Reaches | By |
|---|---|---|
| Everyone who may read pages | the images that references name, published and in drafts | a link that reads one file for 5 minutes |
| Editors and publishers | one new object per request | a link that writes it for 5 minutes and reads nothing |
| Editors and publishers | committing what they uploaded, for an hour | `upload`, which is sealed for them |
| Somebody with `read files` of their own | committing a file they can read | `file_id`, looked up as them |

- **A link is a bearer link.** It works for whoever holds it, signed in or not,
  until it expires. That is why it is short. It names no person and holds no
  credential. Do not store, log or share one: ask again. The plugins keep links
  out of their logs and errors.
- **invariant:** the plugin's key reads every file of every group, so
  `wiki.image.save` uses it only for an `upload` it sealed for this caller
  (`uploadSeal`). A file id proves nothing; omni is asked, as the caller, whether
  they may read it. Being in the file's group is not enough.
- **invariant:** what is committed is what was checked. An upload link still works
  while the save looks at the bytes, so `git.write` is told their sha256.
- **An upload belongs to nobody's account.** Its row is owned by the plugin's, in
  `.wiki-images/uploads` of the caller's billing group, else the first of their
  groups in sorted order: a group's bytes stay in the group. People with `read files`
  there can see it, as they could see the uploads of older clients.
- **The key that seals uploads ends with the process.** After a restart of the
  plugin an upload not saved yet is `NOT_ALLOWED`, and the client uploads again.
- **SVG cannot be uploaded.** It can hold script, which runs when its link is
  opened rather than shown, and garnish draws no SVG in a page. SVG files already
  in the repository are still answered, and somebody with their own grant can still
  save one by `file_id`.
- **Cleaning up.** An hourly sweep, which also runs at startup, deletes what is
  older than a day in `.wiki-images/uploads`, saved, abandoned or never sent, with
  its bytes. The copies made for reading are the git plugin's, which deletes them
  the same way after 7 days.
- **Storage.** The links are omni's own presigned links
  ([Files & storage](../../files-and-storage.md)), on the local adapter too. An
  adapter that takes no `PUT` (Cloudinary, the reference adapters) cannot take
  uploads, and Google Drive's download links need an omni credential as well.

## Missing pages

A handler that names one page and finds no such page answers a refusal with code
`NOT_FOUND` ([Plugins](../../plugins.md#refusal-codes)), so a client tests the
code and not the message: `wiki.page`, `wiki.history`, `wiki.get_page`,
`wiki.image.save`, the `wiki.review` handlers, `wiki.pdf` and `wiki.pdf.outline` (also their answer to a
caller outside the group), and `wiki.save` / `wiki.save_many` for a `body` or
`source` with no `base_version` on a page that does not exist. The messages still
read `wiki: page not found…`. A draft read that fails for another reason (an
unknown draft, a git failure) has no `NOT_FOUND` code.

## Redirects

A link and an address find a page by its file's path. When none has it, two more things
are tried, by the link check, `wiki.page {link}` and so by every client:

- **The wiki's redirects**, a file `_redirects` in the content folder, in the form that
  Netlify, Cloudflare Pages and GitLab Pages read (`internal/validate/redirects.go`):

  ```
  /old/setup     /guides/setup.md
  /staff/*       /people/:splat
  /runbook/*     #/runbooks/:splat
  ```

  Both sides are percent-encoded addresses from the wiki's root. A `*` ends an address and
  stands for its rest, `:splat`. A target that starts with `#/` is an address of the
  application, such as a page of [another repository](#several-repositories). It is what
  keeps the links of others alive when a page moves, and those of the site a wiki
  replaces. It is a file of the repository, so it changes with the pages, in a draft too.
- **The address a site generator gives the page**: lower case, with hyphens for spaces and
  without the characters Hugo drops, so `/guides/first-steps/` is `guides/First Steps.md`.
  Two pages with one such address are not chosen between.

A page that exists goes before a redirect, and a redirect never leads to another. The
check still reports a link that is wrong in letter case alone, or lacks the `/` before a
path from the root, with the right form to put there; whoever follows it gets the page.

## The change event

The plugin publishes the ephemeral event `wiki.changed` on the channel of the
same name ([Subscriptions & events](../../subscriptions-and-events.md#ephemeral-pubsub-publish-without-a-row)):

```graphql
subscription { events(types: ["wiki.changed"]) { eventType payload } }
```

The payload is `{ draft, head?, paths? }`. `draft` is `""` for the published
pages, else the draft's id. `head` is the commit, when known. `paths` are the
repository paths that changed, left out when there are more than 50 or they are
not cheaply known: read again whatever you hold of that draft. It never carries
page text. It is published only once `wiki.tree`, `wiki.page` and the draft
handlers answer the new state, and not when the operation failed.

| When | `draft` | `paths` |
|---|---|---|
| A reload of the published pages (`git.changed`, `wiki.refresh`, a publish, a save) found other pages or another commit, or loaded them for the first time | `""` | the pages added, changed or removed; none on the first load or when only other files changed |
| `wiki.save` / `wiki.save_many` saved | the draft | the files of the save |
| `wiki.image.save` wrote an image | the draft | the image |
| `wiki.review.comment`, `wiki.review.write` changed something | the draft | the page, and the one it was moved from |
| `wiki.draft.create`, `wiki.draft.discard`, `wiki.draft.discard_any`, `wiki.draft.comment`, `wiki.draft.assign`, `wiki.draft.rename` | the draft | none |
| `wiki.draft.sync` merged | the draft | none |
| `wiki.draft.schedule`, `wiki.draft.unschedule`, or a schedule that was cancelled or failed | the draft | none |
| `wiki.draft.revert` took changes back | the draft | the files |
| `wiki.draft.publish` landed (after the event for the published pages) | the draft, which is usually gone | none |
| A publish committed to the draft (trunk merged in, `signed:` keys, PDFs, legacy comments moved), even if it was then refused | the draft | when known |

- A reload that found nothing new says nothing, so calling `wiki.refresh` on an
  event does not echo.
- A save is announced once, after its reviews are written, and also when that failed.
- Signing, withdrawing and asking for signatures are not announced, and neither
  is a write to a draft through the git plugin's own handlers.
- Like every ephemeral event it has no replay: read again after reconnecting.
- Every subscriber may learn draft ids and page paths. `wiki_reader` already
  lists both (`wiki.drafts.list`, `wiki.draft.details`).
- The channel is declared in `wiki.dsl` and granted in `roles.txt`
  (`subscribe channel:wiki.changed`, every role). Until an operator applies the
  fragment, publishing and subscribing are refused; the plugin logs the failed
  publish and the operation stands.

**A repository of a group** announces on `wiki.repo.changed` instead, with `repo` in the
payload. That channel is `scoped`: an event names the repository's group, and only
subscribers whose grant reaches it hear it.

## Editing a page together

People who have the same page of a draft open edit it together over the channel
`doc.wiki.<draft id, escaped><page path>`
([Subscriptions & events](../../subscriptions-and-events.md#editing-a-document-together)).
The plugin declares the family `doc.wiki.*` and takes no part in it: garnish's editors
talk to each other, and the page is saved as usual.

- `wiki_editor` and `wiki_publisher` may listen and publish. `wiki_reader` may do
  neither: the events carry text that is not saved yet, and publishing changes what the
  others have in front of them.
- The grant is for every page of every draft, as the editors' other grants are.
- In a repository of a group the name is
  `doc.wiki_repo.<group id>/<repo>/<draft id, escaped><page path>` and the family is
  `scoped`: a client publishes with the group's `groupID`, and takes part only where the
  grant reaches it. A client that has roles in several groups leaves out an event whose
  group is not the one in the name.
- Until the fragment is applied the names fall under core's `doc.*`, which nobody
  holds, and until the module is enabled again a group's editors do not have the grant.
  Each person then edits alone.

## Capabilities

The plugin asks its store what it can do. A store is a `backend.Store`: it lists
and reads pages and declares its capabilities, and a handler reaches anything
else through `backend.As`. The git backend declares all of them; the server
backend (`WIKI_BACKEND=server`) declares `reader` only. The plugin logs the
list at startup. A handler whose capability is missing answers `wiki: this needs
the git backend: the store has no "<capability>" capability`.

| Capability | Interface | Store methods |
|---|---|---|
| `reader` | `Reader` | list, read |
| `versions` | `Versions` | head, read a version, history |
| `commit` | `Committer` | commit |
| `drafts` | `Drafter` | list, create and discard drafts, a draft's changes |
| `publish` | `Publisher` | publish |
| `draft_files` | `DraftFiles` | read and write a draft's details |
| `blobs` | `Blobs` | assets, listing, stat, write an upload, export |

Every handler needs `reader`. "Besides" is what a handler needs on top of it; a
draft read (`draft` set) also needs `drafts`.

| Handler | Besides `reader` |
|---|---|
| `wiki.tree`, `wiki.page`, `wiki.languages`, `wiki.page_path` | nothing; the age of translations and `wiki.page {version}` need `versions` |
| `wiki.refresh`, `wiki.meta_schema`, `wiki.find_pages`, `wiki.get_page`, `wiki.search`, `wiki.views.describe` | nothing |
| `wiki.search.query`, `wiki.search.answer`, `wiki.search.options`, `wiki.search.feedback`, `wiki.sheet.*` | nothing |
| `wiki.grep`, `wiki.plan_addition`, `wiki.extract_additions`, `wiki.check_coverage`, `wiki.check_text` | nothing |
| `wiki.pdf`, `wiki.pdf.outline` | nothing (with `blobs` and `versions` a document reads one commit) |
| `wiki.history`, `wiki.get_history` | `versions` |
| `wiki.history.restore` | `commit`, `versions`, `drafts` |
| `wiki.validate`, `wiki.inbound`, `wiki.problems` | `versions`, `blobs`; scope `draft` also `drafts`, `draft_files` |
| `wiki.save`, `wiki.save_many` | `commit`; a `base_version` also `versions`; a `review` or `moved_from` also `draft_files`, a `review_version` `versions` |
| `wiki.save_page` | `commit`, `drafts`, `versions` |
| `wiki.apply_addition`, `wiki.apply_additions` | `commit`, `drafts`, `draft_files` |
| `wiki.data.read` | `blobs`; a `link` also `versions` |
| `wiki.image.read`, `wiki.image.upload`, `wiki.image.save`, `wiki.image.import` | `blobs` |
| `wiki.draft.pages` | `drafts` |
| `wiki.draft.create`, `wiki.draft.discard_any` | `drafts` |
| `wiki.draft.discard` | `drafts`, `draft_files` |
| `wiki.draft.comments`, `wiki.draft.comment`, `wiki.draft.assign`, `wiki.draft.rename` | `draft_files` |
| `wiki.review.read`, `wiki.review.comment`, `wiki.review.write` | `draft_files`, `drafts`; a `review_version` also `versions` |
| `wiki.drafts.list`, `wiki.draft.details`, `wiki.list_drafts`, `wiki.get_draft` | `drafts`, `draft_files`, `versions` |
| `wiki.draft.publish` | `publish`, `drafts`, `draft_files`, `commit`, `versions` |
| `wiki.draft.publish_check`, `wiki.draft.schedule`, `wiki.draft.unschedule` | as `wiki.draft.publish` |
| `wiki.draft.sync`, `wiki.draft.revert` | `commit`, `drafts`, `draft_files`, `versions` |
| `wiki.signatures.state`, `wiki.signatures.request`, `wiki.signatures.unrequest`, `wiki.sign`, `wiki.sign.withdraw` | `drafts`, `draft_files`, `versions` |
| `wiki.signatures.history` | `publish` |
| `wiki.can_publish` | nothing: it answers for the caller's grant, not the store |
| `wiki.autolink` | nothing; with a `draft` also `drafts` |
| `wiki.improve` | nothing: it does not read the store |
| `wiki.access` | nothing: a missing `commit` or `publish` answers `false` |

The per-draft store and the validation engine are wired only when the store
declares `drafts`.

## Several repositories

One wiki can show several repositories, each with people of its own. The repository
in `WIKI_GIT_REPO` (the git plugin's first, when that is empty) is the wiki's first;
`WIKI_REPOSITORIES` lists the others, as a JSON list on one line:

```ini
WIKI_GROUP_ID = 0d2f…
WIKI_TITLE = Guides
WIKI_REPOSITORIES = [{"name":"runbooks","title":"Runbooks","group_id":"5b0c…","content_dir":"docs"}]
```

**A repository belongs to a group**, and who may do what in it are the wiki roles held
in that group or one above it. There are no other roles and no table of who may use
which repository: an operator enables the module for the group and adds people, as for
one repository. Somebody who publishes in one repository and has no role in another
does not learn that the other exists.

- Every handler and model tool takes `repo`, the name; without it the call is about the
  first. One gate stands before all of them (`repositories.go`): it finds the
  repository and asks omni whether the caller's grant on that very handler reaches its
  group ([Plugins](../../plugins.md#one-plugin-several-groups)). A repository one may
  not use and one that does not exist are both `NOT_FOUND`.
- `wiki.repos {}` → `{ repos: [{ repo, title, description?, group_id?, access: { read,
  edit, publish } }] }` lists those the caller may read, in the configured order. It
  answers with one repository too, and is a model tool when there are several.
  With `rows: true` it answers rows, for the page `wiki_index` (`pages/wiki_index.glimmer.go`):
  a card for an operator's screen that sends a wiki to the search index again. The rows are
  those of the repositories where the caller may (`wiki.reindex`), and without one there is no card.
- Drafts, reviews, checks and PDFs are each repository's own; two repositories may have
  a draft of the same name. A signature row carries the repository, and no repository
  reads another's rows.
- A copy of a picture and a drawn PDF are kept in the repository's group, never in
  another group the reader is in.
- The entry's other settings are the keys of `wiki-plugin.ini` without `WIKI_` and in
  lower case. What says what a repository is (`title`, `description`, `content_dir`,
  `language_folders`, `rules_page`, `git_worktree`) an entry has or has not; the rest, such as the
  brand, is the first's unless the entry has its own. `git_repo` is the name.
- With `WIKI_SEARCH_REPO_ID` set, each repository has its own index,
  `<that id>-<name>` unless `search_repo_id` says otherwise, found by those who may
  invoke `wiki.page` there (`read_grant`, [search](../search/search.md)). A hit's
  address starts with the repository's name.
- With several, every repository names a group, the first too; the plugin says what is
  missing and does nothing until it is there. With one and no `WIKI_GROUP_ID`
  everything is as without this section.

The name is what a client puts before the addresses of the repository's pages, so
choose one that is no folder of the first repository. Going from one repository to
several: set `WIKI_GROUP_ID` to the group that has the wiki roles today, or everybody
whose role is in another group loses the first repository.

A page links to a page of another repository with the address the client gives it,
`#/runbooks/guides/setup/`. The checks take a link that starts with `#/` for an address
of the application and do not look behind it: the writer may not be allowed to read
that repository, and an error would say what is in it.

## The content folder

A repository may hold more than a wiki. `WIKI_CONTENT_DIR` (git backend only) names
the folder of it that is the wiki's root: with `content`, the file
`content/guides/setup.md` is the page `guides/setup`, a link to `/guides/setup` leads
to it, and nothing says `content`. Empty, the default, makes the repository's root
the wiki's.

- **Pages** (`.md`, `.ss`) are only those in the folder. Other files in it (images beside a
  page) belong to the wiki too. Nothing else in the repository is listed, linked or
  read, whatever path a caller sends.
- **`static/`, `pdf/` and `_drafts/`** at the repository's root keep their places and
  names: `/images/x.png` is still `static/images/x.png`, and the archive of a page is
  `pdf/<the page's path in the wiki>/`. A folder of one of these names inside the
  content folder holds pages like any other, but its other files are not reached.
- **A draft that changes files outside** can only have been made with git. The wiki
  shows the rest of it, and refuses to publish it, naming those files, because nobody
  could see them in the wiki.
- **Set it before the wiki is used.** Signature records and review comments are kept
  under a page's path in the wiki, so changing the folder later leaves them under the
  old one, and the search index keeps the old addresses until its repository is
  emptied. Drafts, pages and history are the repository's and follow.

**invariant:** paths are converted in one place, `backend.InFolder`, which wraps the
store where it is opened (`gitOpener`). Every handler, the validator, search, PDFs,
signatures and the model tools see the wiki's paths and never the repository's.
`TestContentFolder_EveryHandler` calls every handler and tool in such a repository,
and fails for one it has no call for.

## Languages

`WIKI_LANGUAGE_FOLDERS` names a folder per language, the default language first, all
in one folder and written from the repository's root (`content/en, content/de`). With
a content folder they are directly in it. Without the setting the wiki has one
language and the rest of this section does not apply.

- **A link that starts with `/`** is looked for in the folder of the page's own
  language, then as it is written from the root, then in the default language's folder.
  So `/tides` on a German page is `de/tides.md`, or `en/tides.md` while nobody has
  translated it, and `/de/tides` works from anywhere. A page that only some third
  language has is a broken link. A page outside the language folders has the language
  its file name ends in, if any.
- **The menu** (`wiki.tree`) is one language's: `lang`'s, by default and for a language
  the wiki does not have the first one's. `lang` may be a list, as a browser has it
  (`de-AT,fr`), and a region the wiki does not have stands for its language. It holds
  what is in that language's folder, without a node for the folder itself, and beside it
  the pages outside the language folders that are not another language's. Slugs and
  paths stay whole (`de/tides`). A page nobody has translated is not in it; a link to it
  opens the default language's. `root` is the language's front page, else the default
  language's, else the wiki's own. The answer says which language it is (`lang`) and
  which there are (`languages: [{ code, name, folder }]`), each named in its own
  language, with its region only where two would have one name. With `files: true` it is
  every folder as it is instead, which a client needs to move or delete one.
- **The same page in another language** (`wiki.languages`) is the one with the same
  address, without language folder and ending: `en/tides.md` is `de/tides-de.md`, and
  `en/guides/_index.md` may be `de/guides.md`.
- **A file name may end in its language** (`tides-de.md`, `tides-pt-BR.md` for
  `pt_BR`), and links leave the ending out. In a language folder the plain name comes
  first; elsewhere, where `tides.md` is the default language's page, a page's link
  finds its own language's first. A link that ends in `.md` means that very file
  before any other.
- **Images** have no language: their addresses mean what they do everywhere.
- **Guides** ([guide files](#guide-files), and pages that are one) find their pages in
  the language folder they are in, with or without a `/` in front and with or without
  the ending. A guide outside the language folders serves every language: its pages are
  those of the `lang` asked for, by default the default language's.
- **Signatures** are for the default language only
  ([Electronic signatures](#electronic-signatures)).

`validate.Languages` is the rule; `broken_link`, `wiki.page {link}` and
`wiki.get_page` all use it.

## Translations

In a wiki with [languages](#languages) every page of the default language has, in every
other language, a translation that is one of:

| State | |
|---|---|
| `current` | it says what the page says |
| `stale` | the page has changed since |
| `missing` | there is none; `path` is where it would go |
| `failed` | the last try to translate it failed, for the reason in `error`; forgotten an hour later or with a restart |

What a translation was made from is remembered in the table `WikiTranslations`: a
translation in one version says the same as a page in one version, because the model made
it from that version, found that the change of the page does not touch it, or because
somebody said so (`wiki.translation.confirm`). A translation nothing is known about, such
as one written by hand or before there was a table, goes by the times of the commits: it
is stale when the page's last one is newer. That is one `git.times` per draft and commit.

`changed: true` lists only what a draft makes stale, for a client to offer before it
publishes. It holds no publish up. `extra` are pages in another language that translate
no page of the default language.

### Translating

`wiki.translate` starts a job and answers at once; `wiki.translate.status` tells how it
goes. Each translation is saved to the draft as soon as it is done, as an edit of the
person who started the job, with the same checks as any save. Without a draft they go to
that person's draft "Translations". Publishing is what it always is.

- **What is translated**: `pages` (a page into all languages, a translation again into its
  own), a `folder` of the default language, what a draft `changed`, or every page;
  `languages` narrows it, and so does `only`: `missing`, or `stale` for those and the
  ones that are out of date. Only markdown pages in the default language's folder are.
- **The model** is asked through the chat plugin
  (`chat.openai.completions`, model `default`), as the person who started the job. So the
  operator's choice of a model holds here too, what it costs counts against that person's
  [quota](../../quotas-and-rate-limits.md), and they need the role `chat_user` beside
  `wiki_editor`; `model` in `wiki.translations` says whether the caller can. A sign-in
  lasts about an hour: a job that is longer stops there and says so, and starting it again goes on with the rest.
- **An update** sends only the parts of a page that changed, with what stands around them.
  The rest of the translation stays word for word, what people have improved included. That
  takes the version the translation was made from; where it is not known, the page as it
  was when the translation was last saved stands for it. When the two do not correspond
  the whole page is translated again.
- **The checks**: a translation whose headings, lists, tables, code, links or images are
  not the page's is sent back to the model once with what was wrong, and is a failure if
  it still is not right. Nothing broken is saved.
- **What a person should look at**, such as a paragraph left in the source language or a
  term the guidance wants otherwise, is a comment on the translation in the draft's
  [review](#comments-and-suggested-edits), beginning with "Translation check:", and in the
  job's `review`. Translating the page again replaces those nobody has answered.
- **Images** that a page has in its own language's folder are copied beside the
  translation when it has none there.
- **At once** a server has 8 pages at the model, and one job per draft; the next one waits.
- **Cancelling** stops the questions that are out and saves nothing more. What was saved
  stays in the draft.
- **A restart** ends the jobs that run, for they run with a person's sign-in. What they
  saved stays, and the same request again goes on with what is left.

### Guidance for the translator

`glossary_<code>.md` in a language's folder (`de/glossary_de.md`) tells the model how to
translate into it, in prose, and is no page to translate itself.
`wiki.translation.guidance` makes one to fill in. The checks read some of it too:

- under a heading with "preferred terms", a table of term, translation and notes: where
  the page has the term, the translation must have its translation;
- under a heading with "never use", a table of form, replacement and notes: a form with a
  replacement is replaced, one without is reported; between slashes it is a regular
  expression;
- `register: formal` or `register: informal`, alone on a line, or a sentence that asks for
  the formal one;
- `italics: keep`: words in italics are names and stay as they are;
- `Do not translate product names: Tideline, Quay`.

A new language is one more folder in `WIKI_LANGUAGE_FOLDERS`, which the operator sets;
the guidance can be its first file.

## Guide files

A file that ends in `.manifest` is a guide: a menu, and a document to print. As soon as
a wiki has one, `wiki.tree` answers the guides instead of the folders. Each line is one
of these, and spaces around it do not count:

```
// a comment
# On board
$ deck/board.md
deck/ropes.md
## Night
deck/watch.md
safety.manifest
```

- **`#` and a name** is a section, in the one before it that has fewer `#`.
- **A path that ends in `.md` or `.ss`** is a page of the section above it. It is written from the
  language folder (without languages, from the wiki's root), with or without a `/` in
  front and without the language's ending; case counts only where two names differ by it.
- **`$` and a path** is the section's own page: it opens with the section, and names it.
- **A path that ends in `.manifest`**, written from this guide's folder, puts that
  guide's sections here. They are chapters of their own, after the one the line is in.

The guide's own page, its title in the menu and on the cover of the PDF, has the guide's
name: for `books/crew.manifest` it is `crew.md` in the language folder, else beside the
guide. `partial: true` there lets a print leave parts out. Guides stand in the order of
their pages' `weight`, then title.

- **invariant:** a guide outside the language folders serves every language, and one in a
  language folder is of that language.
- Pages and sections that a language does not have are left out, and so are hidden ones,
  except for an editor (`include_hidden`, or a draft).
- An editor also gets a last node, `unlisted: true`, with the pages no guide has in their
  folders. Readers find those by search, links and addresses.
- A guide's node has `guide`, its file. The nodes in it are sections (with `page` when
  they have one) and pages; none has a `folder`, and a page may be in several guides.
- `wiki.tree { files: true }` is the folders all the same.
- Moving or deleting a page does not change the guides that name it. A save or a
  publish that leaves a line of one leading nowhere is refused, like one that leaves a
  broken link, so the guide's text goes along in the same save.

A store that lists only pages (the `server` backend) has no guide files.

### Editing a guide

`wiki.save_many` writes, makes and deletes a guide like a page: `path` and the whole text
as `source`, with the same `base_version`. It may be empty. Reviews, front matter and
`wiki.save` are for pages only. [`wiki.guide`](#handlers) reads one with what each line
leads to, and does the same for a text that is not saved yet.

The errors of a guide, each with its `line`:

| Code | The line |
| --- | --- |
| `guide_not_found` | names a file that is in no language of the wiki (for a guide in a language folder: not in that one), or a guide that is not there |
| `guide_not_markdown` | is neither a section, a page nor a guide, like `#Deck` without the space |
| `guide_section_without_name` | is a `#` and nothing else |
| `guide_orphan_section` | is a section deeper than the first level with none above it |
| `guide_intro_without_section` | has a `$` and no section above it |
| `guide_second_intro` | has the second `$` of its section |

A page that only some languages have is no error: translations come later. `wiki.guide`
tells which are missing.

### A guide's change log

The own page of a guide is the front of a printed book, and often where its readers learn
what changed. With `WIKI_GUIDE_CHANGE_LOG = on` a draft that adds, changes or deletes a
page of a guide is published only when it changes the guide's own page too, the one in
the language of that page. The refusal is `change_log`, with `change_logs: [{guide,
title, page, pages}]`; `wiki.draft.details` has the same list ahead of time. The publisher
sends `skip_change_logs: true` to publish all the same, a `minor_correction` is not asked
about, and a guide without a page of its own never is. The default is `off`: in many
wikis that page is an introduction, and nothing is wrong with one that stays as it is.

## Search for a screen

`wiki.search.query { query, mode, lang?, guides?, unlisted?, exclude?, k? }` answers
published pages, with the places in them in plain text and the bytes to mark:

```json
{"hits": [{"path": "bread.md", "slug": "bread", "title": "Bread",
           "sections": [{"title": "Rye", "trail": ["Baking"], "anchor": "rye",
                         "excerpt": "We bake it daily.", "marks": [[3, 7]]}]}], "total": 1}
```

| `mode` | Finds | Answers |
|---|---|---|
| `smart` | by meaning, through the search plugin's `search.query` and as the caller | one hit per passage in order of rank, 10 unless `k` (at most 20); a page can come twice |
| `word` | whole words in any case, in the title and the text; with a `*` inside words too | each page once, with every section the words are in; `cut` once there are 500 places |
| `title` | a part of the title, then of the path | at most 50 pages |

`word` and `title` look through the pages this plugin serves: they work without a search
plugin and answer for what is published now. The words are looked for as a reader sees the
line; when they are only in its markup, such as a link's address, the line is shown as it
is written. `anchor` is the heading's by GitHub's rule, `-1` and on for one that comes again.

**Scope.** In a wiki with languages a search is about the pages of `lang` (the default
language without it) and of no language, and the default language's that `lang` lacks.
`guides`, a list of guide files, keeps it to their pages, `unlisted` adds the pages no
guide has, and `exclude` leaves pages out by path. Hidden pages are found, and so are
unlisted ones: search is how a reader gets to them.

`wiki.search.answer { question, split?, style?, instructions?, … }` is the search plugin's
[`search.answer`](../search/search.md#answers) in the same scope: `sources` are hits as above, with
`cited`, and numbers count them from 1. It runs as the caller too. The server gives it a
minute.

`wiki.search.options {}` says what the caller can use, `smart` and `answers`, with the texts
and limits for writing how answers are to be. Both are false without the search plugin
(`WIKI_SEARCH_REPO_ID = "-"`) or without a grant on it: a person needs the search plugin's
`search_user` role besides the wiki's.

`wiki.search.reports` lists the last 200 rows of `WikiSearchFeedback`, the newest first, for the
page `search_reports`, a card for an operator's screen. It comes with a role that may do
everything in the wiki (`wiki.*`), and it reads the table as the caller, so who has no `read`
on the table, which `system_admin` has, is refused and sees no card.

`wiki.search.feedback { query, path?, comment?, kind? }` adds a row to `WikiSearchFeedback`,
a table of the plugin's [schema fragment](#electronic-signatures): something a person `reported`, or a
question that stayed `unanswered`. Who it was is who the server vouches for. No role can
read the table by itself.

**In the index** each page's title and front-matter `description` go before every passage of
it, so a page is also found by what its description says. A changed description is indexed
again like a changed text.

## Help with writing

Two handlers take a piece of markdown and answer another version of it. They write
nothing: the client shows the differences as
[suggested edits](#comments-and-suggested-edits), and the editor decides.

- **`wiki.improve`** has a model write it better. It asks through the
  [chat](../chat/chat.md) plugin's `chat.openai.completions` with the caller's delegated
  token, so the wiki has no model and no key of its own, the caller needs the
  `chat_user` role too, and the cost counts as theirs. `WIKI_IMPROVE_PROMPT` is what the
  model is told: empty for the built-in words (fix the grammar, make it clearer, keep the
  meaning, the language and the links), `-` to switch it off, and then no text goes to a
  model. The text may have 50,000 bytes. The answer comes within three minutes.
- **`wiki.autolink`** links the pages that the text names by their title, without a
  model. The first mention of a page is linked, in whole words and any case, and the
  longer of two titles counts. A title is left alone when two pages have it, when it is
  one word of three letters or fewer, and when the text links to its page already. Only
  pages in the language of `path` that the menu shows are linked.

- **invariant:** an answer the model did not finish is refused, never passed on.
- **invariant:** `wiki.autolink` adds nothing but links, and none in a heading, a link,
  code or HTML.

## Model tools

The plugin also advertises model-facing tools on `/mcp`, each under its name with
`_` for `.` (`wiki_get_page`). They are handlers like the others: a person's client
calls them over `/plugin/<name>`, and what each needs is a grant to invoke it.
Readers have the first seven, editors all of them. No tool publishes: what an agent
writes is a draft, and a person publishes it.

With [several repositories](#several-repositories) every tool takes `repo`, and
`wiki.repos` is a tool too.

- `wiki.find_pages { query (required), k? }` — find pages whose title or slug
  contains `query` (case-insensitive). Title matches are listed first, then
  slug-only matches, each group sorted by slug; hidden pages are left out;
  `k` defaults to 10 and is capped at 25. Output is plain text, one line per
  page: `N. [<title>](/<slug>) — `<path>`` (a blank title falls back to the
  slug). Returns `No wiki page title or path matches "<query>".` when nothing
  matches.
- `wiki.get_page { slug | path }` — read one page as text: `# <title>`, a
  blank line, `Page link: [<title>](/<slug>)`, a blank line, then the page
  body as stored. A slug copied from a link is normalised (spaces, `#fragment`,
  leading `/`, trailing `/`, trailing `.md` are stripped); a folder link
  (`setup`) reads `setup/_index`, and a page of a wiki with
  [languages](#languages) is found without its language folder or ending. Hidden pages are readable. An unknown slug is
  an error. With `source: true`, or a `draft`, it answers the file as it is stored,
  front matter included, as JSON: what an agent changes and saves.
- `wiki.search { query (required), k?, mode? }` — search the wiki's indexed
  pages with the search plugin's hybrid retrieval, over the wiki repository
  only (`allowed_repos` names the repository the plugin indexes into, so the
  model need not know its id). `k` defaults to 8 and is capped at 20; `mode` is
  `hybrid` (the default), `semantic`, `text` or `filename`, and anything else is
  an error. It **runs as the caller**: the request carries the person's
  delegated token, never the plugin's own key, so the person needs their own
  grant to invoke `search.query` and sees only what they may see. A request with
  no caller token — a plugin caller, a server dispatch — is refused `NOT_ALLOWED`
  without sending anything, and `WIKI_SEARCH_REPO_ID = "-"` (no search client)
  is reported as a configuration error. The text lists each hit as
  `### <rank>. <breadcrumb>`, then `Page link: [<same label>](<url>)`, then the
  excerpt, then a `Read a whole page with wiki_get_page {"slug": ...}` pointer
  for the top hit, and **ends with the search plugin's own `## Sources` list**
  (`results_glfm`) passed through verbatim, so the consumer renders the same
  citations it renders for `search_find`. Zero hits answer
  `No wiki page matches "<query>".` with no sources section.
- `wiki.grep { query, folder?, k? }` — the lines of the published files that have a
  literal text, whatever its case, as a word of its own; `*text*` also finds it
  inside words. It reads front matter and hidden pages too. `k` is 50, at most 200.
- `wiki.get_history { path, draft?, limit? }` — who changed a page, when and how.
- `wiki.list_drafts { mine? }` and `wiki.get_draft { draft }` — what is being worked
  on, and what keeps a draft from being published: errors, suggestions nobody has
  answered, signatures that are missing.
- `wiki.save_page { path, content, message, draft?, draft_name? }` — replace a whole
  file in a draft, a new one without `draft`. **It saves a page with errors**, which no
  other save does ([Enforcement](#enforcement)), and answers `validation_errors` for the
  whole draft: an agent makes several pages that link to each other one call at a time,
  and has to be able to put them right. Such a draft cannot be published. Content
  without front matter keeps the front matter the page has.

These ask the operator's model through the [chat plugin](../chat/chat.md), as the
person who asks: they need `chat_user` besides, and it is their quota. Without a chat
plugin they answer an error that says so.

- `wiki.plan_addition { text, path?, exclude_prefixes?, ... }` — where one fact belongs:
  the page, a line of it to follow or to replace (`anchor_text`), and the words to put
  there. The model never writes a page. It names the line, which is looked up in the
  page, so nothing else can change. The plan says what the wiki already says like it
  (`already_in_wiki`, `duplicates`). Nothing is written.
- `wiki.apply_addition` (needs no model) — carries a plan out: a new draft with the
  change as a pending [suggestion](#comments-and-suggested-edits) and a comment that says
  where it comes from. A table row, a line of code or a step between two numbered ones
  cannot be suggested; there the draft's page has the change itself
  (`status: "edited"`).
- `wiki.extract_additions { text }` and `wiki.apply_additions { additions }` — the same for
  a long text: its facts one by one, and up to 20 plans in one draft. Changes of the same
  line are put together when they can be (`merged`), else the later is left out
  (`rejected`).
- `wiki.check_coverage { question, answer, exclude_prefixes?, k?, recheck? }` — whether the
  wiki states every fact of an answer somebody once gave. The model has to quote the wiki
  for each, and a quote that is not in the passage counts for nothing; the verdict is
  worked out from the facts, not taken from the model. What is missing is searched for
  again by its own words. It searches as `wiki.search` does.
- `wiki.check_text { text }` — holds a text against the organisation's own rules, kept on
  the page `WIKI_RULES_PAGE`. It exists only when that is set. There is no verdict without
  the rules: a page that is gone, or has next to nothing on it, is an error.

There is no API key to manage: the plugin runs on the server's host and
takes an ephemeral key from the loopback-only `/plugin/bootstrap`
endpoint at startup.

## Enforcement

The wiki writes pages only through `wiki.save_many` and `wiki.save`, and
publishes only through `wiki.draft.publish`, so every writer that uses the wiki
(the editor, MCP, agents) is held to the same rule: a change that causes a new error anywhere is refused, and
errors already present are reported but never block. The responsibility
follows the change. The one exception is `wiki.save_page`, which keeps the error in the
draft and reports it; the publish refuses it all the same.

- **Saves** validate with scope `change`: the touched pages, plus every page
  with a link or image into a changed path. A delete that leaves inbound links
  is refused unless the same save removes them. The commit is pinned to the
  snapshot that was validated: `expect_head` for an existing draft, `from` for
  a new one. If the draft moved in between, a caller that pinned `expect_head`
  gets `moved`; otherwise the save starts over once from the new head and is
  validated again, then answers `moved` if the draft moved again.
- **Publish** validates with scope `draft` and passes the two validated
  commits to `git.publish`, which refuses if either moved (see above). When the
  draft and trunk have both changed a file, the gate first has git merge trunk into
  the draft and validates the result, so what is checked is what gets published.
- What stays open: `wiki.validate` with
  scope `draft`, and the drafts list, check a file both sides changed as the draft
  has it, until a publish merges the two; and a caller holding the git plugin's own
  `git.publish` or `git.worktrees.merge` (its `git_writer` role) can land a draft
  without this gate, **signatures included**. Narrow that role before relying on
  signatures.

## Comments and suggested edits

A comment on a page's text and a suggested edit (track changes) are the page's
**review**. The form, what an anchor is and how two copies merge are glimmer's
([Saved review state](../../../../../glimmer/docs/kb/widgets/editors/review.md)); the
wiki stores it, and decides who may change what. The rules are
`plugins/wiki/internal/review`, the handlers `review.go`.

**Where it is.** One file a page on the draft's details branch,
`review/<page path>.json` (`review/guides/setup.md.json`). It is never in the page
file: a page saved with a suggestion pending has the text without it, the same
version, and the same [fingerprint](#electronic-signatures) to sign. It is never on
trunk, so the published pages have no reviews and `draft` is required. It is in no
listing of the draft's files or changes. It goes when the draft does.

**`version`** is the blob id of the page's review file: it changes only when this
page's review does. Send it back as `review_version` with a review that was read at
it.

### The names of people

A review holds user ids, and no wiki role may read `users`. So the plugin answers
the names with the review: `people` is `{ <user id>: <display name> }` of those who
wrote a comment or a reply in it, or whose suggestion is in it.

- `""` is an account **without a name**. The client says so in its own words. An id
  that is **not there** has no account (any more).
- There is no `people` when the review names nobody, and when the lookup failed: the
  review is answered all the same. Keep the names already known.
- **invariant:** an answer names only people who are in it, and tells nothing else
  of them: never an email address. A name that is an address counts as none.
- Drafts hold addresses (`creator`, `assignee`, a comment's `author`). `creator_name`,
  `assignee_name` and `author_name` are the name of the account with that address,
  else the address, which the answer holds anyway.
- Each answer takes one lookup, with the plugin's own `read users`.
- An editor can put any user id on a suggestion and assign a draft to any address, so
  an editor who knows either can learn the display name on that account.

### Changing a review

The state a client sends is merged into the stored one, and the answer is the
result, which replaces what the client holds.

- **Leaving an item out does not remove it**: the sender may not know it. What is
  gone is an id in `removed` (its time is ignored). A removed id never comes back,
  so a stale copy that still has the item brings nothing back.
- A client may send all it holds or only what it changed. With all, it should send
  `review_version` too: what comes back as it was read is then no change, even if
  someone else has changed it since. Without it, every item that differs from the
  stored one is a change by the caller, so an old copy reopens a thread closed
  meanwhile, or is refused for it.
- **invariant:** a request is carried out whole or refused whole. A refusal is
  `NOT_ALLOWED`, names every item it is about, and nothing is written.

| Change | Who |
|---|---|
| Add a thread or a reply | Everyone with the handler. A reply to a removed thread is refused |
| The text of a thread or a reply | Its author |
| Close, reopen or move (`anchor`) a thread | Its author, or an editor |
| Remove a thread (with its replies) or a reply | Its author, or an editor |
| Add, change or remove a suggestion | An editor |

An editor is whoever came through `wiki.review.write` or `wiki.save_many`, so the
server's grant decides. In `wiki.review.comment` a suggestion sent as it is stored is
not a change.

What the server decides, whatever was sent:

- **Times.** A new or changed item gets the server's time, or one second more than
  it had when that is not later, so that a change is always the later copy in a
  merge. Of a reply that is `at`, the only time it has; a thread and a suggestion
  keep `at` and get a new `updated`. An unchanged item keeps its times.
- **A comment's author** is the caller's user id. A client that has other people's
  unsaved comments from shared editing leaves them for those people to save.
- **A suggestion's `by`** is kept when it is a user's id, because people editing
  together save each other's suggestions; else it is the caller. It never changes
  afterwards. Who saved it is the author of the details commit.

A review is refused over 1 MiB, 2000 comments, replies and suggestions, or 20000
bytes in one post (`NOT_ALLOWED`), and with a `v` above 1 (`UNSUPPORTED`). The newest
5000 removed ids are kept. A stored review that cannot be read is never written over.

All details files of a draft share one version, so any other write to them makes a
review write stale. It then reads, merges and writes again, up to ten times with a
short random pause.

### Reviews in a save

`wiki.save_many` checks everything first, the reviews included, then commits the
pages, then writes every review change of the save as one details commit: the merged
reviews, those of moved pages, and the removal of deleted pages'. `wiki.save` and a
save that sends neither field do the last too. Two commits can part:

- **`review_error`** on a `saved` answer means the pages are saved and none of the
  review changes are. The client keeps its state and calls `wiki.review.write` for
  each page that sent a review, with the same `review`, until it is answered; for a
  moved page with `moved_from`, which the draft no longer has. Sending it twice is
  harmless. Until then a suggestion that the saved text already contains is still
  pending, and stops a publish.
- A **deleted** page whose review was not removed still answers `wiki.review.read`,
  and an editor may still remove its suggestions with `wiki.review.write`. A page made
  there later does not get it.
- **Undoing a deletion** is a save that creates the page with its old `review`. A
  deletion sets the review aside in `review-deleted/`, which nothing counts, and an
  editor's items found there come back with their authors and times. A page simply
  made again at that path starts with none.
- Send `moved_from` for a move. Without it the comments arrive as new ones, by the
  person who moved the page.

A save with no draft whose text is trunk's has nothing to commit and is refused, so
the first comment on a published page needs `wiki.draft.create` first.

### Publishing with suggestions

A draft with a pending suggestion is not published: the draft is deleted
afterwards, and the suggestion would be lost. The refusal, `unresolved`, comes before
anything is written and names the pages. It counts every page in the draft's details,
also one the draft does not change or no longer has, and a review that cannot be read,
which may hold some. Open comments do not stop a publish and go with the draft.

The gate looks once more right before `git.publish`, and holds the review writes of
its own process until the draft is gone. A draft kept because its
[record](#publishing-signed-pages) is unfinished keeps its reviews, and a suggestion
made on it meanwhile stops the publish that would delete it. A draft landed with the
git plugin's own `git.publish` is not checked.

## Publishing at a set time

`wiki.draft.schedule` has the plugin publish a draft at `publish_at` (RFC 3339, from a
minute to 90 days ahead), in place of an earlier schedule. It refuses, as data, what no
time will mend: `invalid`, `unresolved` and `change_log` as `wiki.draft.publish` answers them, and
`moved` when `head` was sent and is not the draft's commit. Signatures are looked at when
the time comes, so people may sign until then. `scheduled` answers `schedule: {publish_at,
by, by_name, message?, minor_correction?, state, error?}`, which `wiki.drafts.list`,
`wiki.draft.details` and `wiki.draft.publish_check` also give for a draft that has one.

- **invariant:** what is published is what was scheduled. A schedule belongs to one
  commit of the draft; any save, image or revert after it cancels the schedule, and a
  comment on the draft says so. The commits a publish makes itself, and a
  [sync](#bringing-in-published-changes) that left nothing to settle, take it along.
- **invariant:** it is published in the name of the person who scheduled it and with
  what they may do **then**: the plugin asks the server whether they may still publish
  ([Work done later](../../plugins.md)). Somebody who lost the role, or whose account is
  disabled or gone, publishes nothing.
- When the time comes it runs the same gate as `wiki.draft.publish`. A refusal ends the
  schedule as `failed`, with the reason in `error` and in a comment on the draft. A
  failure of the machinery (git or the network) is tried three times first.
- The plugin looks every 30 seconds and after a restart, so a draft whose time passed
  while it was down is published when it is back.

The schedules are in the table `WikiSchedules`, one row per draft, and not in the draft's
details in the repository: whoever can push there could then have a draft published in
somebody else's name. Until an operator applies the fragment, `can_schedule` is false
and scheduling is refused with the reason.

## Bringing in published changes

`wiki.draft.sync` merges the published pages into a draft, which publishing does by
itself unless both changed the same text. git merges what it can. For a page it
cannot, `plugins/wiki/internal/merge` does: the draft keeps its text, and the
published text of each clash becomes a [suggested edit](#comments-and-suggested-edits)
by "The published page", which people accept or decline like any other. Until then the
draft [cannot be published](#publishing-with-suggestions), so nothing published is
undone unseen.

The answer is always data:

- `synced` (`head`, `trunk`, `suggestions: [{path, count, published}]`): merged;
  the listed pages have clashes to settle.
- `up_to_date`: the draft has everything published.
- `conflict` (`head`, `trunk`, `choices: [{path, kind, key?, draft, published,
  draft_version?, published_version?}]`): what cannot be a suggestion. `kind` is
  `setting` (a front-matter key both changed; the whole front matter without `key`),
  `text` (a clash in a table or a code block) or `file` (one side deleted it, or it is
  no page). Nothing was written. Send the same request again with `head`, `trunk` and
  `choices: [{path, kind, key?, take}]`, `take` being `draft` or `published`. Choices
  made about other commits are not used; the answer is then a new `conflict`.
- `unresolved` (`suggestions`, `message`): clashes of an earlier sync still wait.
  Merging again would lose what they are about.
- `moved` (`head`): a save landed meanwhile. Nothing was written.

- **invariant:** the suggestions are in the draft's details before the merge is
  committed, so no merge exists whose clashes nobody can see.
- A merged draft may have errors neither side had, such as a link to a page the other
  deleted. They stop the publish, not the sync.
- What counts as published is what the git plugin last pulled.

## Mail about drafts

The plugin mails people through `comms.send`, after the request it is about and never
failing it; a mail that cannot be sent is logged and not tried again. Each person gets a
mail of their own, with a link to the draft when `WIKI_APP_URL` is set.

| Event | Who is mailed |
|---|---|
| `wiki.draft.assign` gives the draft to somebody who did not have it | them |
| `wiki.draft.comment`, or a new comment thread on a page's text (`wiki.review.*`, or saved with the page); replies mail nobody | the owners of the pages the draft changes, its creator, and those mentioned |
| `wiki.save` or `wiki.save_many` on a draft signatures were asked for | those it now waits for who were never mailed, or have signed since they were |
| a scheduled publish happens (`publishNotice`) | the signers of the draft's pages and its creator |

A recipient is always an account: a user id, or an address or a name that names one. A name
two accounts share names neither. Mentions are those picked from a list
(`[@Name](user:<id>)`), `@address` and `@name`, the part of an address before its `@`.
Assignment and comment mail goes only to people who may invoke `wiki.save`, publish mail to
those who may invoke `wiki.page` (`canPerform` with `user`), so no text a user writes can
send mail outside the wiki's people. The caller is not mailed about their own act.

`WIKI_NOTIFY = on` sends all of the above; it is off by default. Asking for signatures
mails either way.
`WIKI_MAIL_NAME` is what the mail calls the wiki, its title when empty. In a repository of
a group only people whose role reaches that group are mailed, and links lead into it.

## Electronic signatures

A page whose front matter names signers (`signatures:`, alias `approvers:`) has to
be approved by each of them when a draft changes it, and cannot lose them, or be
deleted, without one of them. The rules are
`plugins/wiki/internal/sign`; the handlers are `sign_state.go`,
`sign_handlers.go` and `sign_request.go`; the publish gate's part is
`sign_gate.go` and `publish_record.go`.

**What needs signing.** The pages a draft adds or changes, and the pages showing
an image it adds, changes or removes: a signature covers the images, so a new
picture under an approved page needs approval again. Where
`WIKI_LANGUAGE_FOLDERS` lists the wiki's language folders, only pages in the
first one are signed; the rest are translations. A page whose text and images are
the published ones again needs nobody.

One function, `sign.WhoMustSign`, decides who has to sign a change, from the
published and the draft copy of the page. The published copy is trunk's as it is
now, read at the same commit as everything else, never as it was when the draft
began.

**What a signature covers.** The page's exact bytes without its `signed:` key, and
the version of each repository image it shows, as one fingerprint (`v1:...`).
Saving the page, or swapping an image, gives a new fingerprint, and the old
signatures stop counting without anything being updated. A signature on a deletion
has a fingerprint of its own (`deletion-v1:...`), over the page's path, the
published page's exact bytes (`signed:` included) and the images it shows. A change
to the published page ends it, and it never counts as a signature on a page, nor the
other way round.

**Signing.** The client shows the page, then sends back the fingerprint
`wiki.signatures.state` answered with a [signing proof](../../auth-and-identity.md#fresh-sign-in-the-signing-proof).
The proof says who and when; the handler checks what. It reads every page from
one snapshot of the draft, and each must need this caller's signature and have
exactly the fingerprint sent, or nothing is recorded for any page. For a page with
`change: "D"` the client shows the published page, and says that it goes. A proof is used
up even by a refusal, so check the state before asking for the sign-in. The name
and address are the account's (an account with no name is refused), the title is
the request's, and the meaning is always `approved`. Being named, on the draft's
copy of the page or in its `any_of`, is the only thing that lets a person sign it: no
role does, so readers hold `wiki.sign` and publishers cannot sign for anyone.

**Asking.** Nobody can sign until an editor asks. Asking is refused while the
draft has new errors (fixing one clears every signature), when no page needs a
signature, or when a page's signers cannot be read. Who asked and when is stored
in `signatures.json` on the draft's details branch with compare-and-swap, so it
makes no commit on the draft; the emails go out after that through `comms.send`,
one per person, to everyone still to sign except the person asking. A failed email
is reported and tried again at the next ask. Asking again emails only people still
missing, and nobody more than once in ten minutes.

### Losing a signer or a page

| The draft | Who has to sign |
|---|---|
| Adds signers, or only spells or orders the list differently, or moves it between `signatures:` and `approvers:` | Everyone on the draft's list |
| Removes or replaces some of the published signers | Everyone on the draft's list. A published signer who stays is among them, so nothing more is asked |
| Replaces all of them | Everyone on the draft's list, and any one of the published signers |
| Drops the list, or empties it | Any one of the published signers |
| Deletes the page | Any one of the published signers |
| Moves or renames it, also out of the signed languages | Any one of the published signers for the old path; everyone on the new page's list for the new one |

- The person who approved it is on the published page's `signed:` block with the
  others, though its list no longer names them. A deletion leaves no block; its rows
  are in the history of the old path.
- **invariant:** a published page loses a signer, or goes, only with the signature of
  someone it names, made for exactly that change. `minor_correction` cannot do
  either.
- **A published list that cannot be read** names nobody who could be asked. A draft
  that gives the page a list that can be read is published on the signatures of the
  people on it. One that drops the list or deletes the page is `undetermined` until
  then. It is no way to shed a signer: the gate publishes no page whose list it cannot
  read, nor one whose list would become unreadable with `signed:` in place, so such a
  page was there before signatures or was pushed past the wiki.
- A draft that removes a page's whole front matter leaves nowhere for `signed:`, so
  the page cannot be signed. Keep the block, without the list.
- When trunk has changed the text of a page the draft deletes, git cannot merge the
  two and the publish answers `conflict`. Save the published text to the draft to
  keep the page, and delete it in another draft.
- A page that no longer names signers keeps the `signed:` block of its last approval
  when it is edited later. The block's fingerprint says it is about the older text.

**When every signer of a page has left.** Nobody can then replace the list or delete
the page through the wiki, and no role changes that, publishers and `system_admin`
included. An operator can change the page past the wiki: with a commit pushed to the
repository's main branch, or by landing a draft with the git plugin's own
`git.publish`, which needs `git_writer`, `git_publisher` or `system_admin`. Neither
looks at signatures, and neither leaves a row in `WikiSignatures`: the only record is the git
commit, so say in its message who decided it. Put a list with people who are still
there on the page, and the wiki's rules apply again from then on. Better not to get
there: name two signers, and replace a person before their account goes.

### The problems page

`pages/problems.glimmer.go`, kind `problems`, is the list of `wiki.problems` as a whole
page, for a host that shows served pages (garnish's `app/servedpage`): it gives the
parameter `draft` and the commands `open` (with `href`) and `close`.

### The search page

`pages/search.glimmer.go`, kind `search`, looks for pages by meaning, by word and by title,
with an answer above them where the search plugin has a model, and takes reports about the
results. The host gives the parameter `lang`; as its row the search that an address asks for
(`query`, `smart`, `word`, `title`, and `in`, the guides, `:unlisted` for the pages in none);
and the commands `searched`, with the same values after each search, `open` (`href`),
`answers`, its list of questions, and `close`. The handlers are those of the search with
`rows`: `wiki.search.options { rows: true }` has the guides to choose from,
`wiki.search.query { rows: "ways" | "writer" | "hits" }` the ways that are on, whether an
answer is written, and a window of what one way found, and `wiki.search.answer { rows: true }`
the answer with its places. For a caller who may use `wiki.search.feedback` it also notes a
question that the pages do not answer, and only they are offered to report the results. The
button for `answers` is there for who may have [a list of questions](#the-list-of-questions).
A wiki of several repositories is searched one at a time. A host that lets the person choose
which fills the slot `repositories`, before the ways to search, and has `repositories` true in
its row. Without that the slot takes no room.

### The list of questions

`pages/answer_sheet.glimmer.go`, kind `answer_sheet`, has a model answer a list of questions
from the published pages, for a questionnaire that somebody sent or to check what the wiki
says. The host gives the parameter `lang` and the commands `open` (`href`), `close` and `save`
(`name`, `text`), which gives the person a file. "Open a CSV…" needs a client whose served
pages can ask for one: the argument `file` of `wiki.sheet.load` names its ending with `File`,
and the handler gets `{name, data}`, `data` in base64. In a client without these two the
questions are typed or pasted, and nothing is saved. No page opens this one: the
[search page](#the-search-page) has the command `answers`, and the client decides what it opens.

The questions come from a CSV file, are pasted into a row (a column of cells or lines becomes
a row each) or typed. A row has the question, instructions of its own, the answer, which can be
corrected, which of the questions in it are not answered, and the pages it rests on; one that is
unticked is left out of the row's next answer. "How to answer" replaces the model's instructions
for all rows, and rows answered with others are offered to be answered again. "Stop" drops the
questions that are not with the model yet. The page shows twenty rows, and more when asked.

**The file** has the columns Question, Instructions, Answer, Sources, Cited Sources, Unanswered
Questions and Sheet Instructions. A file that is loaded is read by the same headings, in any
order and with any of them missing; "Questions" and "Original Input" also head the questions,
"Output" the answers and "Input Sources" the sources. Without a heading for them the questions
are the first column, and nothing else is read. It is text in UTF-8, with commas, or with
semicolons or tabs when its headings have them. Rows with an answer are not asked again, also
in somebody else's file: empty its column Answer to have them asked. A cell that starts as a
formula does starts with a space in the file, so that a spreadsheet takes it for text. With
`WIKI_APP_URL` each source has its web address.

**Who may** have an answer written has a list: the search plugin's `search_user`, on a wiki whose
search plugin has a model, beside a role of the wiki. The plugin asks for each request, as the
caller, and refuses everybody else; the page then says so and offers nothing. `wiki_viewer` has
none of `wiki.sheet.*`, since a key with it could clear the list of its owner. Each question is
asked as the person, and counts for their quota.

**What is kept.** One person has one list for each repository, in the memory of the plugin. No
table has it, so it is gone when the plugin starts again and a day after its last use: the page
is for work, and the file is what is kept.

| At most | |
|---|---|
| Questions in a list | 1000 |
| Text in a list | 4 MB |
| A file that is loaded | 5 MB |
| Questions of one list that are with the model at a time | 6 |
| How long a question waits for its turn | 55 minutes; then its row says so |
| Lists for a repository | 200; one that was not used for an hour makes room, else the next person is refused for now |

### The history page

`pages/page_history.glimmer.go`, kind `page_history`, is a page's versions and what may be
done with them. The host gives the parameters `draft`, `path` and `title`, the slot
`comparison` (with `version` and `before`), and the commands `open_version`, `save_pdf`,
`restore` and `close`. It asks before `restore`, and offers it to editors only.

### The list of drafts

`pages/draft_list.glimmer.go`, kind `draft_list`, has a card for each draft. Opened, a card
shows when the draft was last changed, what is still to do in it, the files it changes and
the discussion. The host
gives the parameter `draft`, the one that comes first and open, `""` for none; the slots
`changed_file` (`draft`, `path`, `status`, `version`, `before`) and `discussion` (`draft`);
and the commands `open_draft`, `open_page` (`draft`, `path`, `at`), `publish`, `discard`,
`rename`, `assign`, `copy_link`, `signatures` and `new_draft`. It is asked for again after
`wiki.changed`. Its lists are `wiki.drafts.list { rows: true }`, which also says what
the caller may do, and `wiki.draft.details { rows: "open" | "changes" }`.

### The question before a publish

`pages/draft_publish.glimmer.go`, kind `draft_publish`, says what stands in the way of
publishing a draft and what goes with it, and asks when. The host gives the parameters `draft`
and `name`, publishes, and says how that went. Its one list is `wiki.draft.publish_check {
draft, rows: true, minor?, unlogged?, later?, at? }` with the choices the person has made; the
answer has a row for each page to look at, and what the page shows: `about`, `stop`, `warn`,
`info`, which choices to ask, and in `ok` and `ready` what the button says and whether it is
on. The commands are `send` (`draft`, `head`, `minor`, `unlogged`, `later`, `at`), `translate`,
`signatures`, `open_page` (`draft`, `path`, `at`) and `close`. Who may not publish sees what
stands in the way and that it takes a publisher. It only advises: a publish checks again.

### The questions of a sync

`pages/sync_questions.glimmer.go`, kind `sync_questions`, asks which side a draft is to have
where `wiki.draft.sync` answered `conflict`. The host gives that answer's `head`, `trunk` and
`choices` with the `draft`, and has the command `bring_in` (`draft`, `head`, `trunk`,
`choices`, each with its `take`), which sends the call again. The page asks
`wiki.draft.sync { rows: true, draft, asked, choices?, of?, take? }`: it words the questions
and keeps what was chosen, and merges and writes nothing.

### What a draft changes

`pages/draft_changes.glimmer.go`, kind `draft_changes`, lists the files that a draft changes
beside what changed in the one selected: at first `path`, the page that the host opens it
from. `wiki.draft.details { rows: "changes", front }` also says what may be done with each.
The host gives the slot `changed_file` and the commands `open_page`, `close` and
`undo_change` (`draft`, `path`, `status`, `title`), which asks first, since the page may be
open with text that is not saved.

### Renaming and assigning a draft

`pages/rename_draft.glimmer.go`, kind `rename_draft`, gets `draft` and its `name`, and sends
`wiki.draft.rename`. `pages/assign_draft.glimmer.go`, kind `assign_draft`, gets `draft`, a
`title` and `assigned`, the address of who has it now, lists `wiki.people { rows: true,
query, assigned }` and sends `wiki.draft.assign`. Both close with the command `close`.

### The print page

`pages/print_choice.glimmer.go`, kind `print_choice`, chooses what of a guide, a folder or a
page is printed. The host gives what `wiki.pdf.outline` takes and a `title`, and has the
command `print` (`exclude`), since it saves the file. The page asks `wiki.pdf.outline { rows:
true, exclude, checked, unchecked, find, do }` after every tick: `exclude` is the choice as it
was answered before, `checked` and `unchecked` the boxes on the screen, and `do` a button's
`all`, `none`, `back` or `remove`. The answer has the parts in their sections, `exclude` as it
is now, and in `links`, `back` and `remove` which links would lead nowhere and what can be
done about them.

### The guides page

`pages/guides.glimmer.go`, kind `guides`, lists the guides of the published pages, or of the
draft that the host gives as `draft`, with how many lines of each need a look: `wiki.guides {
rows: true }`. In a draft, an editor can delete a guide, and make one with `wiki.guide.create`,
which the page then opens. The
commands of the host are `open_page`, `close`, and `delete_file` (`draft`, `path`, `title`),
since the file may be open.

### The languages page

`pages/languages.glimmer.go`, kind `languages`, shows how the translations of the wiki stand,
or of the draft that the host gives as `draft`: `wiki.translations { rows: "files" }` has the
pages of the default language in their folders with a chip for each other language,
`rows: "languages"` the languages with their counts and guidance, and `wiki.translate.status {
rows: true }` the jobs that run and those of the caller that ended, until they are put away.
Both say `again` while a job runs. What a page, a folder, a language or everything offers is
in the columns, and only for a caller who may use the model. The commands of the host are
`translate` (`draft`, `pages`, `folder`, `languages`, `only`), since a host tells of a job on
every page, and `open_page`.

### The signatures view

`pages/signatures.glimmer.go` is built into the plugin and served by `wiki.views.describe` as kind
`signatures`. It is one push-only row: the host pushes the whole
`wiki.signatures.state` answer for a draft, or the `wiki.signatures.history`
answer for a page, with `id` set to the draft or the path. Both answers carry
the lists as lines too, since a view label holds a string:

| Widget | Column |
|---|---|
| `wiki-signatures-status` | `status_text` |
| `wiki-signatures-signers` | `signers_text`: per page, who must sign |
| `wiki-signatures-signed` | `signed_text`: who has signed and when, and what no longer counts |
| `wiki-signatures-waiting` | `waiting_text`: who is still waited for |
| `wiki-signatures-title` | `last_title`, the title the person can change before signing |

A page's record names nobody it waits for, so its `signers_text` and
`waiting_text` are empty. The buttons carry the commands `signatures.sign`,
`signatures.withdraw` and `signatures.request`, with no arguments; the host
owns them, and hides or ignores them where they do not apply (a page's record).

- **invariant:** the view signs nothing by itself. The host calls `wiki.sign`
  only when the signed-in person presses Sign: after showing them the pages with
  `can_sign`, with those pages' `fingerprint`s, the title in
  `wiki-signatures-title` and a fresh [signing proof](../../auth-and-identity.md#fresh-sign-in-the-signing-proof).
  `signatures.withdraw` is `wiki.sign.withdraw` for each page `signed` by them;
  `signatures.request` is `wiki.signatures.request`.

### The signed block

A published page lists its signatures under `signed:` in its front matter: `email`,
`name`, `title`, `signed_at`, `meaning` and `fingerprint` per person. It can name
someone the page's list does not: the former signer who approved that. Only the
publish gate writes that key.

- A save that changes, reformats, removes or adds it is refused (`signed_changed`).
  The key the published page has is always accepted, so a page can be put back to
  what is published.
- A page copied or renamed is a new page and may not bring the block along. The
  people on it approved the other page; the client takes the key out and the new
  page is signed itself. The old approval stays in the old path's records and
  history.
- What a draft holds is never trusted, since the git plugin can write to it too. The
  gate sets the key of every page the draft brings: from the recorded signatures, or
  back to what trunk has when the page needs nobody.

### Publishing signed pages

People sign the draft's copy of a page, and what reaches trunk is git's merge of the
two. If trunk changed the page, or an image on it, after the draft branched, those
differ, and a clean merge could put text nobody signed under their names. So the gate
lets git merge trunk into the draft first, and looks at the result. A page whose
signatures no longer match is refused with the reason `published_changed`. The draft
then holds both changes, ready to be read and signed again. A deletion that was
signed before trunk changed the page is refused with the same reason, before any
merge.

`reason` is `missing` (people still have to sign), `published_changed`,
`undetermined` (who must sign, or what the page shows, cannot be read) or
`unavailable` (no `WikiSignatures` table; a draft no page of which needs signatures
still publishes).

The steps of a publish, each followed by a fresh look at everything:

| Step | If it stops after this |
|---|---|
| 1. Merge trunk into the draft (only when trunk is ahead) | The draft holds trunk's changes; nothing is published |
| 2. Write every `signed:` key in one commit to the draft | The keys are there; the next publish finds them right, or writes them again |
| 3. Note in the draft's details (`publish.json`) what is to be recorded | Nothing is published; the next publish replaces the note |
| 4. `git.publish`, pinned to the draft and trunk commits just looked at, keeping the draft | The page is published, signed. Publishing again sees that it landed, and goes on with 5 |
| 5. Record a `published` row per signature, a deletion's included | Publishing again finds the rows and goes on with 6 |
| 6. Delete the draft | Done |

The git plugin lets its writers change a draft's details, so a note is believed only
as far as it can be checked: it can record a correction, or the publishing of a
signature that is in the records, and never a signature.

To finish a publish that stopped, publish the draft again. When step 5 fails the
publish stands, and the answer is `published` with `unrecorded: true` and a
`message`; the draft is kept until its record is finished, and discarding it is
refused until then. `trunk_commit` on rows recorded later is trunk's commit at that
moment, which contains the publish; `draft_commit` is always the exact commit that
was published. A draft with nothing to record skips steps 3, 5 and 6: `git.publish`
deletes it.

A signature withdrawn in the moment between the last look and `git.publish` is
published all the same; both rows are in the record.

**Minor correction.** `minor_correction: true` publishes the pages still short of
signatures with the `signed:` block and version the published page has. Every such
page must be published, still in the draft, and signed by everyone it names, with its
version and signers unchanged in the draft, or the publish is refused with the reasons per page in
`correction`. Pages that are fully signed use their new signatures. A page that was
signed in the draft and lost that to a change on trunk is refused once, so that its
signatures are not dropped unseen. The merge commit names the pages, and each has a
`corrected` row with the publisher and the trunk commit.

**Checking a published page.** After a minor correction the `fingerprint` in
`signed:` does not match the page, by design. A check that finds a mismatch must look
for a `corrected` row for the page whose `fingerprint` is the page's own before
calling it tampering. An entry without a fingerprint is older than fingerprints.

### The record: `WikiSignatures`

Declared in `plugins/wiki/wiki.dsl` and proposed as the plugin's schema fragment.
Each row is an event: `kind` is `signed`, `withdrawn`, `published` or `corrected`.
The person on a `published` or `corrected` row is the publisher; `refers_to` on a
`published` row is the signature it published. Rows about deleting a page are under its
path, with a `deletion-v1:` fingerprint.

- **invariant:** the plugin only inserts. It has no code that updates or deletes a
  row (`TestSignaturesAreInsertOnly`). Who has signed is worked out from the rows
  each time, never stored.
- **invariant:** a person's latest row for a page decides. `seq` counts their rows
  for the page, so two rows in one instant, or a clock that went back, stay in
  order; `(request_id, page_path, email, seq)` is unique.
- **invariant:** a row counts only when its whole batch exists. The generated bulk
  create adds rows one at a time, so each row carries `batch_id` and `batch_size`,
  and a failure part way leaves rows that no state counts.
- **invariant:** sending the same request twice records one signature. Pages the
  caller has already signed as they are now are answered with `already: true`; one
  person's requests take turns in the plugin, and between two processes the unique
  constraint refuses the second.
- **invariant:** rows belong to a request (`request_id`, made by the first ask and
  kept until the draft is gone), not to a draft name, which can be used again.
- A save that lands while a signature is being recorded leaves a true row for the
  page that was signed. The answer then has `moved: true` and says which
  signatures still count.

The table is readable and writable by the plugin and by `system_admin`, whose
changes through the API are in the [audit trail](../../audit-trail.md). That is how
signatures from an earlier system are brought: rows with that system's own times
(`created_at` can be given), its name as `auth_method`, and a `fingerprint` with a prefix
of its own, which matches no text here, so they are a record and never count for a draft. Until an operator
applies the fragment, `wiki.signatures.state` answers `available: false` with what
each page needs, and signing, withdrawing and asking are refused with the reason.

## Setting it up

From a server that runs and an operator who can sign in
([Deployment](../../deployment.md#the-first-operator)). `TestWikiE2E`
(`cmd/omni/wikie2e_test.go`) follows this on an empty database and prints each step
with `-v`.

1. Install and configure the git plugin (`GIT_REPO_URL`), then the wiki plugin. Their
   packages' drop-ins approve both. When the pages are in a folder of the repository,
   set `WIKI_CONTENT_DIR` now ([The content folder](#the-content-folder)), and
   `WIKI_LANGUAGE_FOLDERS` when there is a folder per language.
2. For git, then for wiki: `POST /schema/apply {"fragment": "<plugin>", "dsl":
   <proposedSchema of its plugins row>}`, then `POST /accessrequests/approve {"id": <its
   request>, "mode": "extend_role", "role_id": <the role plugin:<plugin>>}`. Both rows
   then say `ready`, and the wiki loads its pages within a minute.
3. Make or choose the group: `mutation { createGroups(input: {name: "Harbour", path:
   "harbour"}) { id } }`.
4. `POST /plugins/enable {"id": <the wiki's plugins row>, "group_id": …}` makes the
   group's roles `wiki_reader`, `wiki_editor` and `wiki_publisher`. Never enable the git
   module for people who are to go through the wiki.
5. `POST /access/add-people {"group_id": …, "role_id": …, "entries": ["…"]}` for each role.
6. **Pictures** need nothing more: the wiki roles read and add them. A role with
   `read files` or `write files` that was made for this can go, once every client in
   use reads `url` and calls `wiki.image.upload`.
7. **Signers** need a name on their account. Signing in through an identity provider
   that sends one fills it in ([Auth & identity](../../auth-and-identity.md#the-accounts-name)).
   For everybody else, such as people who sign in with an email code, an operator
   sets it: `mutation { updateUsers(id: …, input: {name: "…"}) { id } }`.

To upgrade, upgrade omni first, then the git plugin, then the wiki: image links and
the sweeps use arguments an older omni refuses. Install the new plugin, repeat step 2 for it if it reports
`needs-schema` or `needs-permissions`, and repeat step 4 for every group. Until then
readers and editors keep what they had, and saving goes on working. Step 4 ends the web
sessions of the group's members; API keys stay. People without a name who hold an API
key get one the next time they sign in.

## Who can publish

The wiki's role templates (`plugins/wiki/roles.txt`) are instantiated per
group when an operator enables the module for that group, and re-enabling it
syncs the group's roles to the current file (memberships are never touched).

- Every role hears [`wiki.changed`](#the-change-event)
  (`subscribe channel:wiki.changed`). Editors and publishers may also
  [edit a page together](#editing-a-page-together).
- `wiki_reader` browses, validates, reads history, lists drafts, asks what it
  may do (`wiki.access`), reads and adds comments, on the draft and on its pages'
  text (`wiki.review.read`, `wiki.review.comment`), and signs the pages that
  name them (`wiki.sign`, `wiki.sign.withdraw`, `wiki.signatures.state`, `wiki.signatures.history`).
- `wiki_editor` saves drafts, restores earlier versions into them, uploads images, creates and assigns drafts, suggests edits and settles
  suggestions (`wiki.review.write`), brings published changes into a draft
  (`wiki.draft.sync`), takes changes back (`wiki.draft.revert`), asks what stands in
  the way of a publish (`wiki.draft.publish_check`), cancels a scheduled one
  (`wiki.draft.unschedule`), asks for signatures
  (`wiki.signatures.request`, `wiki.signatures.unrequest`) and discards its own.
- `wiki_publisher` (`invoke wiki.*`) also publishes, now or at a set time, discards anyone's draft
  and answers `wiki.can_publish`. The plugin's configuration is not part of `wiki.*`: it
  is that of every repository ([Plugins](../../plugins.md)).
- `wiki_viewer` and `wiki_drafter` are for API keys that do less than their owner
  ([limited keys](../../auth-and-identity.md#limited-keys)). A viewer changes nothing, not even a
  comment, and has no [list of questions](#the-list-of-questions); a drafter does what an editor does but never publishes, whatever the block below says.
  Neither signs.

**Day one, every editor also publishes.** `wiki_editor` carries the four
publisher handlers in a block marked `editors-also-publish`, so publishing
never stops when this version ships, before anyone holds `wiki_publisher`:

- A group not yet re-synced keeps the grants its roles were given when the
  module was enabled, which include `wiki.draft.publish`. Its editors keep
  publishing; the new handlers (`wiki.can_publish`, `wiki.draft.discard_any`,
  `wiki.access`) and the `wiki_publisher` role appear only after the next
  re-sync.
- A re-synced group gets `wiki_publisher`, and its editors keep every
  publisher handler through the marked block.

To make publishing publisher-only later: give the chosen people
`wiki_publisher` in each group, delete the marked block from `roles.txt`, ship
it, and re-enable the module for each group. Doing it in the other order
leaves a group where nobody can publish.

**Approve the plugin's own grants as part of the deploy.** Roles do not cover
this: when the plugin announces a grant it does not hold, the server marks it
`needs-permissions` and files an access request, and every call that needs the
missing grant fails until an operator approves it. What fails depends on the
version being upgraded from:

| New grant | Fails until approved |
|---|---|
| `git.ls` | browsing: the page tree cannot load |
| `git.commit` | every save |
| `git.publish`, `git.changes` | `wiki.draft.publish`, and `wiki.validate` with scope `draft` |
| `git.drafts.meta.read` | `wiki.draft.discard`, `wiki.draft.details`, `wiki.draft.comments`, `wiki.review.read`, `wiki.draft.publish` |
| `git.drafts.meta.write` | `wiki.draft.comment`, `wiki.draft.assign`, `wiki.draft.rename`, `wiki.review.comment`, `wiki.review.write`, and moving a draft's legacy comments on save and publish |
| `git.drafts.list` | `wiki.drafts.list`, `wiki.draft.details`, `wiki.draft.rename` |
| `git.times` | nothing; a translation nothing is remembered of is then never called stale |
| `read users` | `wiki.sign` (the signer's name and address come from their account), saving a suggestion made by someone else, and [the names](#the-names-of-people) in answers |
| `read files`, `write files`, `read folders`, `write folders` | the images of pages and `wiki.pdf` |
| `comms.send` | the emails of `wiki.signatures.request`; the request itself is kept |
| `write channel:wiki.changed` (also granted by approving the fragment) | the [`wiki.changed`](#the-change-event) event; everything else works |

The fragment with `WikiSignatures`, `WikiSchedules`, `WikiSearchFeedback` and `WikiTranslations` is approved separately (`POST /schema/apply`, see
[Plugin-owned schema](../../plugin-schema.md)), which also grants the plugin its own
tables and channel. Until then the plugin reports `needs-schema`. A deployment that
applied an earlier fragment applies this one again for
[`wiki.changed`](#the-change-event), and re-enables the module per group for the
roles' subscription, and for [`WikiTranslations`](#translations), without which the
plugin forgets with every restart what its translations were made from. The signature and review handlers reach
a group's readers and editors when the module is next enabled for it, and `wiki.guide.create`
its editors, drafters and publishers, though the last have it by `wiki.*`: until then they see
"New" on [the guides page](#the-guides-page) and are refused.

The wiki no longer calls `git.worktrees.create` (drafts are made by
`git.commit`), nor `git.show` (`git.log` answers the diffs), so those grants are gone
from the manifest. Upgrade the git plugin
first: `wiki.draft.create` sends `allow_empty`, which an older git plugin
refuses, and `wiki.history` asks for versions, which an older one leaves out, so that
no version of a page opens or comes back.

A server whose approved manifest still lists `git.readdir` is missing all of
them, so the whole wiki is down until the request is approved. Upgrade the git
plugin first (it must already serve these handlers), then the wiki plugin, and
approve its request straight away.

## Permissions manifest

What this plugin may touch is declared in
[`plugins/wiki/permissions.txt`](../../../../plugins/wiki/permissions.txt):
one `<action> <resource>` grant per line. It is built into the program, as are
`roles.txt`, `wiki.dsl` and the screens in `pages/`, so the package installs the
program alone. It is announced at registration and recorded as `declared_permissions`, materialised when an operator approves the AccessRequests ticket the server files (see [Plugins](../../plugins.md) (Permissions)).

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
