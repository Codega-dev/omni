# The schema directory

**Every `*.dsl` in this directory is the schema.** They are merged in file-name
order (`parser.MergeDir`) and parsed as one. There is no privileged file, and
block order carries no meaning — a `ticket` kind may appear before its anchor
and a foreign key may point forward, across files.

The merge is what the server seeds `schema_versions` from on first boot, what
`devops.Apply` regenerates the `generated/` tree from, and what the engine
parses when it runs without a DDL pool. One function, three consumers.

> This replaced a layout where the seed path read `schema.dsl` alone while
> `engine.LoadIR` read every file *except* `schema.dsl`. The two had drifted
> into describing different schemas — 33 tables versus 8, including a `Persons`
> table that existed nowhere else and a `Users` missing half its columns.
> Because a duplicate table is now a parse error, a stale shadow copy fails
> loudly at boot rather than silently shadowing.

## Layout

| File | Owns |
|---|---|
| `core-auth.dsl` | identity, access control, billing |
| `core-audit.dsl` | compliance trail — server-owned append-only AuditEvents (engine core, never a plugin) |
| `core-collab.dsl` | the `doc.*` ephemeral channel garnish's collaborative editor rides on, granted to no role by default (plugins declare their own channels in their fragments) |
| `core-conversations.dsl` | the Conversations chat ticket and TicketCommentTurns — the chat facts a model-written comment carries |
| `core-files.dsl` | the `file` primitive — folder tree and ACLs |
| `core-plugins.dsl` | observed plugin registrations and their health series |
| `core-tickets.dsl` | the ticket primitive — anchor, workflow, comments, attachments, links, tags, templates |

## Where the line falls

A **primitive** is core. A block type the parser knows — `table`, `series`,
`file`, `ticket` — only means something because the engine knows the tables
behind it (`gen/ir` names the ticket anchor literally, `TicketAnchorTable`).
Its appendages are core by extension: workflow, comments, attachments and
templates exist to be reused by every kind.

An **instance** belongs to whoever owns its meaning. `ticket Requirements {}`
is declared *with* a core primitive but nothing in omni knows what a
requirement is — the only mentions in engine code are comments citing it as an
example. Omni serves tickets with `mci.dsl` absent.

The split runs through rows as well as tables: core ships `WorkflowStates`, and
the plugin owning a kind converges the states that kind moves through.

`TestCoreDoesNotDependOnPluginVocabulary` enforces the one-way dependency — a
core table may never reference a plugin-owned one, or that file could never
move out.

## Fragments: the same shape in the database

After first boot the files stop being authoritative — but the *shape* carries
over. Each `*.dsl` seeds a row in `schema_fragments`, named for the file, and
the recorded schema is the merge of those rows in name order, byte-identical to
what `parser.MergeDir` produces from the directory. `schema_versions` is
unchanged and still records the history of merged results actually applied:
fragments are the desired state, `schema_versions` the record of what happened
— the same split as desired versus observed plugin state (one
`plugins` row carries both: the operator switch and the
liveness that answers it).

A fragment can be applied on its own:

    POST /schema/apply {"fragment": "mci", "dsl": "..."}

which plans the merge with that fragment replaced. Omitting `fragment` still
means "here is the whole schema", and those submissions are routed back to
their owning fragments rather than collapsed into core — so a client that knows
nothing about fragments (garnish's UML page reads `GET /schema/dsl` and posts
the merged text back) round-trips unchanged instead of duplicating every
plugin-owned table into core.

## Plugin-owned vocabulary is announced, not shipped

No plugin file ships here. A plugin announces its vocabulary at
registration (`plugin.Plugin.Schema`); the server records it as a proposal
on its `Plugins` row and, once an operator approves it with the fragment
apply, converges it like a file in this directory
(`internal/pluginproto.ConvergeAnnouncedFragment`, proven by its
round-trip test against the mci fragment). Until approval the plugin
reports `needs-schema`.

Withdrawal is deliberately not automatic. Uninstalling a plugin leaves its
tables and rows alone; dropping them plans as destructive and stays an explicit
operator action, because data outlives the plugin that defined it.
