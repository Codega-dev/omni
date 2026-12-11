# Plugin-owned schema

How a plugin gets its own tables, and the rules that keep plugin vocabulary
extractable. Read this before adding a table that is not core.

## Fragments

The recorded schema is a **set of named fragments**, not one text
(`cmd/omni/schemafragments.go`). Each `*.dsl` file in `schema/` seeds one
fragment named for the file, and after first boot the `schema_fragments`
table is authoritative. A plugin that owns tables owns a fragment named for
it (`mci` today). `schema_versions` is unchanged: fragments are the desired
state, versions the history of merged results actually applied.

The boundary is the **fragment's owner**, and for untrusted fragments also
the name. Each fragment row records `owner_kind`/`owner_id`
(`core`, `plugin` + plugin name, or `group` + group uuid); ownership is read
from those columns, never from a naming convention. Core and **packaged**
plugins (`Plugins.packaged`, recorded by the roster's trust-on-install
decision) keep plain table names: `Plugins` and `PluginHealth` carry no
prefix, and if you ship a plugin in the product you should not invent one.
An untrusted fragment — a group's, or a plugin that is not packaged — names
every `table` and `rename` block `<fragment>_<Table>` (rule 5 below), so a
tenant's tables never collide with the product's and a reader can tell who
declared a table from its name.

A plugin is packaged when the roster installed it under
`PLUGIN_TRUST=packaged`: the baseline seed, a drop-in, or dev checkout
discovery (`plugins/<name>`, or an official plugin's own checkout beside
omni's listed in `OMNI_DEV_SIBLING_PLUGINS`), all through
`trustOnInstall`. `mci` is an official plugin shipped from a separate
repo because it is large and optional: its package installs
`/usr/share/omni/plugins.d/mci.json` like every omni plugin package, and in
dev `../mci` is discovered as a sibling checkout, so its fragment keeps
plain names (`HoldoutScores`, `PlanRuns`, ...). A plugin that only
registers (a remote third-party plugin approved by an operator, with no
drop-in) is not packaged, so its fragment takes the prefix. A plugin
name shares one namespace with core tables, group handles and fragment
names (`schemaops.ReservedNames`): a first registration under a name that
list holds is refused naming what reserves it.

## Ownership rules

These are enforced by tests; the test names are the contract.

1. **One declaration.** A table is declared in exactly one fragment. A
   duplicate is a parse error, so a stale copy fails loudly at boot instead
   of silently shadowing (`TestSchemaDirParses`, `blockOwners` dup check in
   `schema/schema_layout_test.go`).
2. **References run toward core, never away.** A core fragment's tables must
not reference a plugin fragment's tables — that would weld the plugin
into omni and the file could never move out. The reverse is fine and
expected: plugin kinds reference Tickets, Users, Groups precisely because
those are the primitives they build on. Plugin fragments must not
reference *each other* either: one plugin's tables are not another
plugin's foundation (`TestCoreDoesNotDependOnPluginVocabulary`,
`TestNoCrossPluginReferences`). Rules 1-4 now also hold at apply time
for runtime fragments: `CheckFragmentReferences` refuses a core or
plugin fragment that reaches into a group fragment, and
`CheckGroupFragment` holds group fragments to the same four rules at
plan and apply — the disk layout tests are no longer the only
enforcement.
3. **Ownership is declared, closed-world.** Every non-`core-*.dsl` file must
   be registered in `pluginOwnedFiles` (`schema/schema_layout_test.go`) with
   the plugin it belongs to. Adding `plugin-foo.dsl` without registering it
   fails the suite — that failure is the prompt to declare the owner, not to
   delete the test.
4. **Untrusted fragments carry their owner's name (rule 5).** In a group
   fragment, and in the fragment of a plugin that is not packaged, every
   `table` and `rename` block is `<handle>_<Table>` with `handle` exactly
   the fragment name and `Table` matching `[A-Z][A-Za-z0-9]*`
   (`schemaops.CheckOwnerPrefix`, one function for both apply paths).
   Core and packaged plugins are exempt. Block names stay global, so
   rule 1 still holds across the prefix.
5. **Withdrawal is explicit.** Uninstalling a plugin leaves its tables and
   rows alone; dropping them plans as destructive and stays an operator
   action, because data outlives the plugin that defined it
   (`withFragment`, empty-dsl removal path).

`ticket` / `file` / `series` / `blob` keywords are **core primitives**, not
plugin markers. A block type only means something because the engine knows
the tables behind it. Plugin vocabulary is ordinary `table` blocks plus,
where the domain fits, the ticket primitive — grouped by fragment, never by
keyword.

## Proposal flow

A plugin delivers its vocabulary by announcing it: it sets
`plugin.Plugin.Schema` to its DSL on registration, and the server
records the text as a **proposal** on the plugin's `Plugins` row. A
proposal is never auto-applied — an operator approves it with the
fragment apply (`POST /schema/apply` with the plugin's name as the
fragment), the same admin gate every core schema change goes through:

1. The plugin sets `plugin.Plugin.Schema` to its DSL on registration.
2. The server records it as a **proposal** on the plugin's
   `Plugins` row and reports the plugin `needs-schema` until an
   operator approves it
   (`TestRegistered_UnapprovedSchemaIsNeedsSchema`,
   `TestRegistered_StaleSchemaIsNeedsSchema`).
3. Approval applies the text as the fragment named for the plugin; once the
   applied fragment matches the proposal, the plugin's own status stands
   (`TestRegistered_ApprovedSchemaKeepsReportedStatus`). The apply re-checks
   the plugin's row at once: a `needs-schema` row whose proposal now matches
   becomes `ready`, or `needs-permissions` when a declared grant is still
   missing, and `plugins.updated` is published with no plugin restart
   (`TestFragmentApplied_MatchingFragmentLeavesNeedsSchema`,
   `TestFragmentApplied_MissingGrantsIsNeedsPermissions`). The plugin's own
   reported status returns at its next registration. Re-applying identical
   text performs the same re-check. Approving the
   fragment also grants `plugin:<name>` the four table actions (`read`,
   `write`, `delete`, `subscribe`) on every table the fragment declares,
   plus the ticket actions (`transition`, `assign`, `change_owner`) on
   every `ticket` block — to `plugin:<name>` and to `system_admin` alike;
   owning the vocabulary and being trusted with it are one decision — and
   revokes those grants on tables the new fragment no longer declares. The
   plugin never declares these grants itself
   (`TestFragmentApproval_GrantsDeclaredTables`).

Approval converges the fragment like a file in `schema/`: the announced
text merges with the core files in fragment-name order and parses as one
schema, with the ownership rules below enforced at converge time
(`ConvergeAnnouncedFragment` in `internal/pluginproto`, proven by its
round-trip test against the mci fragment).

## Marker contract (served text)

The merged text carries provenance as comments: `mergeSchemaFragments`
emits `# --- <name>.dsl ---` ahead of each fragment, and that marked text is
what `GET /schema/dsl` serves (`TestMergedTextCarriesFragmentMarkers`).
Consequences:

- A client can attribute every block to its fragment by scanning markers —
  garnish's UML grouping does exactly this. Markers are the only
  fragment signal in the served text; the describe payload carries none.
- A client that knows nothing about fragments keeps working: whole-schema
  submissions are routed back per block by ownership
  (`TestRouteWholeSchema_PreservesOwnership`), and unknown blocks land in
  `core`. Do not strip or Forge marker lines when pushing schema back; the
  server re-routes by block ownership, not by comments.
- If a deployment predates fragments, markers are absent: fragment-aware
  clients must fall back to treating the whole schema as one group.

## The mci contract (worked example)

The mci plugin announces the vocabulary its suite depends on:
Requirements, Bugs, Tests, Objectives, ObjectiveSamples, AgentSessions,
Tasks, Devs, Designs, Chats.
The mci suite (`../mci`) depends on it in exactly these ways, and no
others:

- Ticket **kinds** by slug: `requirements`, `bugs`, `tests`, `objectives`,
  `tasks`, `devs`, `designs`, `chats`
  (lowercase of the `ticket` block names; see `KindRequirements` et al. in
  `internal/tickets/tickets.go`). Renaming a kind breaks mci at runtime.
- Core tables queried directly: `TicketTemplates`, `WorkflowStates`
  (template/state resolution for those kinds).
- Workflow states are converged per kind at runtime, not declared — adding a
  kind means converging its states, not editing core.

`designs` is the design-round kind: one typed ticket whose computer states
run the design round and the build, and whose human states are where a
person approves, revises or drops.

The contract is pinned omni-side by the announced-fragment round-trip
test (`internal/pluginproto/announced_test.go`), which converges the
announced text with the core files and asserts every touchpoint above —
the file moved, the meaning did not.
