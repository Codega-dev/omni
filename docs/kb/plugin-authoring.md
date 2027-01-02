# Writing your first plugin

This page is the path through plugin authorship, in the order a newcomer
meets things. The reference lives at [Plugins](plugins.md); what follows
is the sequence: prerequisites, the dev loop, the directory, the main,
the first registration, views, packaging, and the context page. It ends
with the checklist `mci plugin check` verifies, so you can confirm each
step as you go.

## Prerequisites: an omni checkout

You need an omni checkout on disk, not just the SDK docs. The SDK is the
`example.com/omni/plugin` module, reached from a plugin's own module by a
`replace example.com/omni => ../..` directive in its `go.mod` — the same
shape every official plugin under `plugins/` uses. The SDK itself imports
`internal/pluginproto` and `internal/eventbus`, which only resolve inside
a checkout: there is no published, versioned SDK artifact to build
against. That is the honest state, not a promise — plan on cloning omni
and keeping your plugin beside it.

## Boot with `omni dev`

Run the server with `omni dev`, not the bare binary. The dev supervisor
starts every checked-out plugin (each `plugins/<name>/` with a `go.mod`)
and rebuilds and restarts it on edit, so your plugin re-registers with
the server on every save with no manual restart. See
[Getting started](getting-started.md) for the dev loop.

## The directory: what a plugin ships

`mci plugin init` writes the files below. A plugin ships all of them that
apply to it:

- `go.mod` — its own Go module (`example.com/omni-plugin-<name>`), with
  `replace example.com/omni => ../..`. Own-module keeps plugin
  dependencies out of the server's `go.mod` and keeps official plugins
  honest: they compile against the same SDK an external author gets.
- `main.go` — credential bootstrap, the `Plugin` value, handler and
  subscription wiring, and `Run`. The next section walks it line by line.
- `permissions.txt` — the declared manifest: one grant per line,
  `<action> <resource>` (`#` comments allowed). Data, not Go, so the checker
  can rewrite it. Built into the program with `go:embed`, like the next three.
- `roles.txt` — the tenant role templates: one `[name]` section per
  role. Absent when the plugin ships no tenant-facing pages.
- `<name>.dsl` (optional) — the plugin's proposed vocabulary fragment,
  set on `Schema` and announced at registration. Absent when the plugin
  owns no tables (a capability such as transcription has none).
- `cards/` and `pages/` (optional) — the glimmer view files the plugin
  serves. Absent when the plugin has no UI.
- `configs/<name>-plugin.ini` — the shipped, read-only configuration
  source the `DeclareConfig` schema derives from (via `ParseIniSchema`).
  Production installs it at `/etc/omni/<name>-plugin.ini`; development
  falls back to the checkout copy.
- The service unit — the systemd unit that runs the plugin as its own
  user (see "Packaging" below).
- The spec — the RPM spec that builds the unit, the binary, the ini
  file, and the roster drop-in.
- The `plugins.d` drop-in — the `{name, package, unit}` JSON file
  installed to `/usr/share/omni/plugins.d/<name>.json` that puts the
  plugin on the server's roster at install time.
- The context page — `docs/kb/plugins/<name>/<name>.md`, the plugin's
  contract (see "The context page" below).

## The main, in order

Every official plugin main follows the same sequence
(`plugins/wiki/main.go` is a small complete one: a few handlers, ini,
roles, packaging, no tables). Each step exists for a reason:

```go
creds, err := plugin.Connect("wiki-plugin", plugin.ConnectConfigFrom(cfg.Endpoint,
    plugin.ReadSecrets(plugin.SecretsPaths("wiki-plugin", "")...), os.Args[1:]))
```

`Connect` picks the credential path for where the plugin runs:
the peer-checked socket on the appliance host, redemption of
`OMNI_ENROLL_TOKEN` (read from the plugin's secrets file) via
`/plugin/enroll` on a remote host with the key persisted to
`<state dir>/omni-credentials.json`, and the loopback-only
`/plugin/bootstrap` HTTP route on a developer machine (see
[Plugins](plugins.md) "Getting an API key"). `ConnectConfigFrom` takes
the endpoint from the plugin's ini, the enrol token from its secrets
file and `--endpoint`, `--ca-file` and `--state-dir` from the process
arguments; none of it is read from the environment. Pass
`<name>-plugin`: a packaged plugin connects as `<x>-plugin` and runs as
system user `omni-<x>`, and the server enforces that pairing.

A remote endpoint must use HTTPS: the SDK refuses to enrol, or to send
a key, over plain HTTP to another machine — a key is never sent to
another machine without TLS. `http://` is accepted only for loopback
endpoints (`localhost`, `127.0.0.1`, `[::1]`). Point `--endpoint` at the
server's HTTPS listener and pass the appliance's CA with `--ca-file` so
the SDK trusts it, including for the enrol request itself.

```go
p, err := plugin.New(creds)
```

`New` builds the `Plugin` from validated `Credentials`: a `Client` for
queries and mutations, and a `Dedup` idempotency guard. It fails on a
missing key before any request goes out — credentials stay fatal, never
reported through registration.

```go
p.Name = "wiki"
```

`Name` is the stable short id announced in the register frame. Without
it the registration is anonymous: the server records nothing, the
plugins page shows nothing, and `RunUnconfigured` has nowhere to report
to. Set it before `Run`.

```go
//go:embed permissions.txt
var permissionsTxt []byte

//go:embed roles.txt
var rolesTxt []byte

if err := p.AnnounceManifest(permissionsTxt, rolesTxt); err != nil {
    log.Fatalf("wiki plugin: %v", err)
}
```

`AnnounceManifest` sets what is announced at registration: `permissions.txt`
as the declared manifest (`declared_permissions`) and `roles.txt` as the role
templates (`declared_roles`); pass nil for a file the plugin does not have. The
files stay data the checker can rewrite, never literals in Go. Templates are never
instantiated at root: an operator enables the module per group with
`POST /plugins/enable`, which creates the `GroupRoles` rows there.

Build the files in: the RPM installs the program alone, and a file that is read
from disk and is not there is an empty manifest, without an error. Which copy counts:

- The program runs from its source (the working directory, or the program's own
  folder, holds the `go.mod` of its module): the files there, so that an edit
  needs a restart and no rebuild. One that does not parse is logged as an error,
  and the built-in copy is announced.
- Anywhere else: the built-in copies. A `permissions.txt` that happens to be in
  the folder a service works in is not the plugin's, and is not read.

A built-in file that does not parse is an error, and the plugin must not run: to
announce no manifest erases the one the server has recorded. `omni dev` rebuilds a
plugin when either file changes. `plugintest.Manifest` is the test that an installed
plugin announces what its source declares.

(`PermissionsFromDir` and `RolesFromDir` read the files from a folder at run
time. They are for a plugin whose files are installed with it.)

```go
p.Schema = relayVocabulary // go:embed-ed from the <name>.dsl file
```

`Schema` is the proposed vocabulary, announced at registration and
recorded as a proposal the server never applies. It exists so schema
changes stay admin-gated: an operator applies the fragment with
`POST /schema/apply`, and until then the server reports the plugin
`needs-schema`. Omit it when the plugin owns no tables.

```go
p.DeclareConfig(fields, values, file, nil) // fields from plugin.ParseIniSchema
```

`DeclareConfig` announces the owned-configuration schema (a
`ConfigField` list, normally derived from the shipped ini file with
`ParseIniSchema`) plus the redacted current values. It exists so
operator-tunable settings are validated, editable from the plugins
page, and persisted to the plugin's ini file — a tunable that exists
only as an env var is a review failure.

```go
p.Handle("wiki.page", srv.page)
p.OnEvent("ticketsEvents", nil, handler) // first line: p.Dedup.Seen(ev)
```

`Handle` registers one reverse-RPC handler, served to callers as
`POST /plugin/<name>`; `OnEvent` subscribes to one engine subscription
field with an optional filter. Handler names follow the
`<name>.<verb>` convention (see [Plugins](plugins.md) "Design rules").
`Handle` exists to serve calls without an inbound port; `OnEvent`
exists to react to engine events. Read caller identity and quota only
from the handler context (`IdentityFromContext`, `QuotaFromContext`),
never from the body — and guard every side-effecting event handler
with `Dedup.Seen` as its first line, because the engine redelivers
after reconnects.

A handler a model should be able to call is advertised with `p.Tool` (or
`p.ToolReadOnly` when it changes nothing): `p.ToolReadOnly("search.query",
description, schema, fn)` registers the handler and a description plus JSON
input schema that omni's MCP endpoint lists and relays. It is opt-in, so
keep it for the few handlers worth a model's context; page RPCs stay plain
`Handle`. See [Plugins](plugins.md) "Tools".

```go
p.RunUnconfigured(ctx, "%s", cfgReason) // or:
p.Run(ctx)
```

`Run` connects everything and blocks, reconnecting on drop with
backoff; it returns terminally only on programmer errors and the
terminal verdicts (`ErrReplaced`, `ErrRegistrationRejected`,
`ErrShutdown`). `RunUnconfigured` registers with no handlers and a
`needs-configuration` reason on the row, so a plugin that cannot do
its job says why on the plugins page instead of crash-looping under
its supervisor. Configuration faults report; operational faults
(database down, network down) exit non-zero and let the supervisor
retry.

## The first registration, live on the plugins page

Start the plugin under `omni dev` and watch its row move through this
sequence:

1. `pending` — the first registration records the announcement
   (handlers, proposed schema, declared manifest) but routes nothing
   to it until an operator flips the verdict with `POST /plugins/approve`
   (handled by `pluginApproveHandler`). Under the default
   `PLUGIN_TRUST` value of `packaged`, a roster drop-in or baseline
   seed row is created approved — the install is the trust decision —
   so a packaged plugin may skip this state; a network-only
   announcement always lands here.
2. `needs-schema` — the server's finding, not the plugin's claim: the
   announced `Schema` does not match the applied fragment. The operator
   approves it with `POST /schema/apply` (handled by `handleApply`),
   the same gate every core schema change goes through. Plugins with
   no `Schema` skip this state.
3. `needs-permissions` — the declared manifest is not a subset of what
   the plugin's role holds. The server files (or updates) one open
   `AccessRequests` ticket in the `system` group carrying the missing
   grants, and the row's status message links it. The operator
   approves the ticket as `extend_role`, which writes the missing
   `RolePermissions` rows. Plugins whose manifest is already covered
   skip this state.
4. `ready` — attached: the router learns the handlers, subscriptions
   are accepted, and `POST /plugin/<handler>` calls reach the plugin.

Rejection, disable, bounce, rotation, and roster reads ride the same
switchboard: `POST /plugins/approve` (verdict, plus `rebind` recovery
when a plugin's identity legitimately changed),
`POST /plugins/enable` and `POST /plugins/disable` (the per-group
module switch and the operator kill-switch, handled by
`pluginEnableHandler` and `pluginDisableHandler`),
`POST /plugins/restart` and `POST /plugins/kill` (handled by
`pluginRestartHandler` and `pluginKillHandler`),
`POST /plugins/rotate` (handled by `pluginRotateHandler`), and
`GET /plugins/desired` (handled by `pluginsDesiredHandler`).

## Views: `cards/`, `pages/`, and the describe handler

A plugin's UI is glimmer files served as bytes, never executed. One
`<kind>.glimmer.go` file per rendered kind under `cards/` (repeatable
units) or `pages/` (at most one, the full view); `plugins/git/pages/`
is the worked example. The file rules (see
[Plugin view files](plugins/views.md)):

- `//go:build ignore` at the top, so the headless plugin binary never
  compiles view files. Only garnish links glimmer and materializes
  them; the plugin only parses with the stdlib (`ValidateGoSource`)
  and serves bytes.
- Layout in `Build()` with catalog constructors; data wires in the
  same file alongside it.
- One describe handler named `<name>.views.describe` (for example
  `git.views.describe`): `ServeShippedViews(name, files)`, where `files`
  is an `embed.FS` of `cards/*.glimmer.go` and `pages/*.glimmer.go`. An
  installed plugin serves the built-in files. One that runs from its source
  reads them there on every call, by the rule for the manifests above.
  `plugintest.Views` is the test that all of them are valid and served.
  `roles.txt` grants it like any handler (`invoke git.views.describe`),
  and tenant templates wildcard it with the handler prefix
  (`invoke git.*`).

Gate every view file with `mci symcheck --glimmer <file>`: it must
report `ok` before the file ships.

## Packaging

The appliance deploys the plugin as one more service under
`omni.target`: a systemd unit (running as `omni-<x>`, restarting
crashes with backoff, holding the state directory and the secrets
environment file), the RPM spec that builds it, and the `plugins.d`
drop-in (`/usr/share/omni/plugins.d/<name>.json`) that upserts the
plugin's row on boot. Installing the package is what puts the plugin
on the roster; under `PLUGIN_TRUST = packaged` it is also what
approves it, while `manual` leaves every row `pending` for an
administrator. `package` and `unit` belong to the package on upgrade;
`enabled` and the verdict belong to the operator and a drop-in never
overwrites them. See `packaging/plugins.d/README.md` for the drop-in
contract.

## The context page

Every plugin ships `docs/kb/plugins/<name>/<name>.md`: the authored
source of truth for what the plugin promises, indexed from
[Plugin context pages](plugins/index.md). It names the handlers, the
manifest, the configuration, and the operational notes — and it ends
with its requirements block, a table query over the component tree so
the contract stays pinned to tests:

    ```omni-table
    query: table
    table: requirements
    columns: [title, origin, coverageState]
    hierarchy: parentId
    insertDefaults: {"component": "plugins/<name>"}
    filter: {"component": {"_in": ["plugins", "plugins/<name>"]}}
    ...
    ```

## Checklist: what `mci plugin check` verifies

Run `mci plugin check` before review; it verifies each item below.
Every item traces to a section above:

- Module shape: own `go.mod` (`example.com/omni-plugin-<name>`)
  with `replace example.com/omni => ../..`, importing the SDK only —
  never `internal/pluginproto` or `internal/eventbus` directly.
- Name consistency: `Connect("<name>-plugin")`, `Name`, the `go.mod`
  module, the `plugins.d` drop-in, the ini file, and the unit agree on
  one name.
- Handler prefix: every `Handle` name follows `<name>.<verb>`, and
  `roles.txt` wildcards and the `<name>.views.describe` handler follow
  it. No name begins with `omni.`: those are the server's own, and it refuses the
  registration of a plugin that has one ([the server's own pages](plugins/views.md#the-servers-own-pages)).
- Manifest: `permissions.txt` parses (`ParsePermissions`), names only
  grants beyond the plugin's own fragment tables, and matches what the
  handlers' GraphQL documents need (`mci perms check`).
- Roles: `roles.txt` parses (`ParseRoles`), each section names tenant
  grants, and invoke lines name announced handlers.
- Fragment: the `<name>.dsl` proposal (when present) converges with
   the core files, references toward core only, and is applied via
   `/schema/apply` — the row leaves `needs-schema` on the apply itself,
   without re-registering.
- Ini: every `DeclareConfig` field derives from
  `configs/<name>-plugin.ini` (`ParseIniSchema`), and running values
  map onto the schema with no drift either way.
- Views: every file under `cards/` and `pages/` carries
  `//go:build ignore`, passes `mci symcheck --glimmer`, and is served
  by the `<name>.views.describe` handler (`ServeViewsDescribe`).
- Packaging: the service unit, the spec, and the `plugins.d` drop-in
  exist and agree on name, package, and unit; the unit runs as
  `omni-<x>`.
- Context page: `docs/kb/plugins/<name>/<name>.md` exists, is indexed
  from [Plugin context pages](plugins/index.md), and ends with the
  requirements block over the plugin's component tree.

## See also

- [Plugins](plugins.md) — the reference: the model, the SDK table,
  auth paths, the envelope, handler modes, permissions, idempotency.
- [Plugin view files](plugins/views.md) — the `Build()` grammar, wires,
  and the designer contract.
- [Plugin-owned schema](plugin-schema.md) — fragments, ownership rules,
  and the proposal flow.
