# Plugin view files are glimmer files

A plugin's UI is not JSON. It is one `<kind>.glimmer.go` file per kind it
renders, checked in beside the plugin under `cards/` (repeatable
pure-composition units) or `pages/` (full views) — the same Build +
Data format garnish designs, editable in the garnish designer as normal.
Plugin shape: any number of `pages/` (each opened by its kind) and of
`cards/`, no painted widgets — plugins compose catalog widgets only. This page exists because every new model gets it
wrong and reaches for JSON; read it before
touching `plugin/views.go`, `plugins/*/views.go`, or any file under
`plugins/*/cards/` or `plugins/*/pages/`.

## The one insight

Compilable Go is configuration. Garnish never compiles or executes a
served view file. It parses it:

- development: the designer opens the file through the filesystem and
  parses with `goread.Parse` (see `garnish/app/models/goread/goread.go`
  — `go/ast` walk of the strictly-shaped `Build()` method, plus
  `datasetio.Parse` for `models.Dataset` vars);
- runtime: the plugin has the same file built in, sends the bytes over
  `"<name>.views.describe"` (`plugin.View.Source`), and garnish parses
  with `goread.ParseSource` — the in-memory variant that exists exactly
  for bytes already in hand.

The parsed document mounts through the shared GlimmerView renderer.
Unknown widgets degrade to notes, unknown commands are no-ops, unknown
tables fail closed at fetch. Nothing executes — not in the designer, not
at runtime. That is what makes serving Go safe.

## The two paths

| | Development | Runtime |
|---|---|---|
| Where | garnish + plugin files on one machine | operator GUI, possibly wasm with no filesystem |
| How | folder loader reads `cards/` and `pages/` directly (`ViewDirs`: one dir per plugin — omni, mci, any roster plugin garnish is made aware of) | garnish calls `"<name>.views.describe"`; plugin returns `source` (`plugin.ServeShippedViews`): the files built into it, or those of its source when it runs from there |
| Parse | `goread.Parse(path)` | `goread.ParseSource(name, bytes)` |
| Edit | designer rewrites `Build()` in place, preserves the rest | read-only; edits happen on disk, refresh picks them up |

Folder docs win per plugin over surveyed ones, so a local edit always
overrides what the plugin serves.

## File rules

- `//go:build ignore` at the top. The plugin binary is headless
  (own Go module, SDK only, no Ebiten) and must never compile view
  files. Only garnish links glimmer and materializes them.
- Layout in `Build()` — the only method the designer rewrites. Imports
  must resolve in garnish (glimmer + garnish packages); they never
  resolve in the plugin, and that is fine because the plugin only parses
  with the stdlib (`plugin.ValidateGoSource`) and serves bytes.
- Wires are `Subscribe` calls whose closure is exactly one receiver call
  (`reload.SubscribeClicked(func() { status.refresh() })`) — the only
  shape `goread` models, so the only shape that survives a designer save.
  The callee is a stub method beside `Build` (parsed, never executed);
  empty closures are dropped on save, so never write one. No `bindData`:
  served views have no fetchable datasets yet, and `gowrite` only emits
  the `// Data` call when datasets exist — a hand-written one would be
  stripped on the first save.
- Data half: fetchable datasets stay `models.Dataset` vars (parsed by
  `datasetio.Parse`). What garnish files don't cover — push-only record
  scopes (`Table ""`: the host pushes the registration row, the view
  never fetches) and controller command wires (`SenderID/Signal/Command`)
  — lives in a `Bindings` const in the same file: JSON inside Go,
  decoded after the AST parse, validated against the parsed tree.
  Keep `Bindings` SenderIDs in sync with the Subscribe calls by
  convention (the designer edits one, a human edits the other — unifying
  them is open work).
  `plugins/search/cards/search.glimmer.go` is the worked example.
- An application that is not the designer reads the same files with garnish's
  `app/servedpage`, and does more with the `Bindings` const than the
  designer shows: `Lists` fills a Tree from a handler of the plugin, window
  by window, `Property` puts a column into any catalog property, `Args` have
  names, and wires take `Changed`, `Submitted` and `SelectionChanged` too.
  The handler of a list embeds `plugin.Window` in its request and
  `plugin.Rows` in its answer (`plugin/rows.go`): rows ready to show, since
  a page has no expressions. `Window.Time` puts a time on the clock of
  `Window.Zone`, the name of the person's time zone (`Europe/Paris`), and on
  UTC where there is none or it is not known. A plugin that uses it imports
  `time/tzdata`, since its host may have no zones.
  A page may also show the row selected in a list, ask before a wire runs,
  leave a slot for a part that the application makes, make a card for
  every row, show a list bit by bit, mark parts of a text (`plugin.Marked`),
  fill a choice, offer a menu, take a table's columns from the answer
  (`Rows.Columns`), have boxes to tick (`Row.Checked`), have a row selected
  until the person selects another (`Row.Selected`), follow what runs
  (`Rows.Again`), draw rows as points of a chart (`Rows.Version` where the
  list is made anew at times), ask for a file (an argument's `File`) and give
  one (the command `save`), and go on after a command with others (garnish
  `docs/kb/pages/servedpage.md`). The designer draws such
  a page without its rows.
- A client lets a page call the handlers of the plugin that served it, and
  the commands that the client itself offers, and nothing else: a handler
  runs with the rights of whoever clicks, so a page of one plugin must not
  reach another's, nor the server's.
- The receiver unwraps at serve time: `goread` roots the tree at the
  hand-written type (a stand-in the live designer resolves through the
  owning package — absent here), so `views.DocFromGoSource` wraps
  children in a synthetic `<kind>-root` Container carrying the receiver's
  props. The served tree is real widgets all the way down.
- Gate: `mci symcheck --glimmer <file>` must report `ok` (Build grammar,
  constructor resolution, member existence, canonical naming per
  `mci/docs/kb/plugins/mci/glimmer-naming.md`). `glimmer-roundtrip` must not drop
  statements — drift shared with checked-in garnish pages (comment or
  ordering canonicalization) is acceptable, drops are not.
- Constructors must name the garnish catalog (`inputs.NewLabel`,
  `inputs.NewButton`, `inputs.NewContainer`, `editors.NewEditor`, …).
  An unknown constructor fails the designer loudly (re-run the widget
  generator) and degrades to a note at runtime — never a blank or panic.

## Wire shape

`plugin.ServeViewsDescribe` emits `{views: [{kind, view, source}]}` — one
entry per `<kind>.glimmer.go` file.

## The server's own pages

omni serves pages too, for what belongs to the server and to no plugin. They are the same
files, in `cmd/omni/pages`, under the name `omni`: a client asks `omni.views.describe` as
it asks a plugin, at `POST /plugin/omni.views.describe`, and a page's lists and commands
call `omni.*` handlers (`cmd/omni/own_pages.go`, `engine.OwnHandler`). No plugin can
register a name that begins with `omni.`. Everybody who is signed in may read the pages,
which hold no data. A handler that is about the caller's own account alone answers everybody
too (`OwnHandler.Public`). Every other one is checked as a plugin's is, by invoke on
`handler:<name>`, which the server grants `system_admin` at every start.

Behind either check stands `personally` (`cmd/omni/own_pages.go`): the handlers of these pages
answer a person's own session or full key, and refuse a limited key, a connected application
and a plugin that acts for somebody. A key that does less than its owner could else make itself
one that does more.

| Page | What it is |
|---|---|
| `access_tokens` | A person's own API keys and connected applications; for an operator also the keys of everybody. The parameter `access` says what a key can be made for. |
| `server_log` | For an operator: the last lines that the server, or a plugin, logged. One card, for a screen with others. |
| `plugin_list` | For an operator: how each plugin does, a restart, and its settings, saved one at a time. A secret is told to be set or not, and changed where the server runs. One card. |

A screen for an operator is put together by the client from cards like these: the git plugin
has `repositories`, the search plugin `search_index` and `overlap`, the wiki plugin
`wiki_index` and `search_reports`. Each shows itself once its owner has
answered this person, so it is not there for who may not see it.

## What not to do

- Do not execute view source anywhere: no `go run`, no yaegi, no
  `plugin.Open`. Parse with `go/ast`, materialize with GlimmerView.
- Do not import glimmer or garnish from a plugin binary. If the SDK
  (`example.com/omni/plugin`) is missing something views need, add a
  minimal stdlib-only helper there — the same rule as any SDK gap.
- Do not invent a second view format. One file, two transports
  (filesystem in dev, reverse-RPC at runtime), one parser family.
