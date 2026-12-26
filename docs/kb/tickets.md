# Tickets

A **ticket** is a unit of work — a bug, a task, a story, a risk, a request,
whatever your team tracks. Tickets carry a title, move through a
**workflow**, link to one another, and nest into a hierarchy. This page is
the guide to working with them.

## Two kinds of ticket, one shared anchor

Every ticket is a row in the shared **Tickets anchor** — the identity that
carries what all tickets have in common: `kind`, title, tree position
(parent + ltree path, ONE tree across all kinds), workflow state, owner,
assignee. Comments, links, tags, and attachments all reference the anchor,
so they work uniformly on every ticket. Who filed the ticket is not stored
on the anchor — the filer lives in the audit trail (and `TicketLog`); the
owner is whoever is accountable for it now, and ownership can change hands.

What extends the anchor depends on how the ticket type was defined:

- **Typed kinds** (`ticket Foo { … }` blocks in the schema DSL) are
  build-time types with real typed columns — filterable, sortable,
  check-constrained. Reads go through a flattened view (`requirements`,
  `bugs`, …) that merges anchor + extension into one logical object;
  writes go through their typed mutations (`createBugs`, …). The shipped
  kinds are **Requirements**, **Bugs**, and **Tests**. Their workflows key
  on `WorkflowStates.ticket_kind`. (A requirement's component is a plain
  `component` column — the canonical path it belongs to — not a ticket
  kind of its own.)
- **Templated tickets** (the **TemplateTickets** kind) are runtime types:
  an admin defines a **template** with custom fields, and the ticket
  carries them in its `data` JSONB — no deploy needed. Priority,
  story points, and dates live here too. Description is an anchor field.
  Their workflows key on the template. Templates are created per group from garnish's Templates
  page; no templates ship with the server.

Bare tickets (kind `ticket` — rows filed directly as `Tickets` with no
specialized kind) move through a `todo` → `in_progress` → `done`
mini-lifecycle. Omni seeds that plain ticket workflow at boot, the same
way it seeds the AccessRequests workflow.

If you only remember one thing: a typed kind's shape comes from the schema
at build time; a templated ticket's shape and lifecycle both come from its
template at runtime. Everything below about templates, custom fields,
priority, and dates applies to templated tickets.

## AccessRequests — the access ticket

**AccessRequests** is a core typed kind for asking for access: who the access
is for (`principal_id` — a human or a plugin account), either a role request
(`group_role_id` — join this role) or a grants request (`grants` — a list of
`{resource, action}` when no role fits), and an `origin` (`human` for a
request someone filed, `plugin` for one the server filed from a plugin's
manifest). Exactly one of `group_role_id` and `grants` is set.

The kind is group-scoped through its anchor, which routes the request for
free: a Sales admin sees Sales requests; plugin requests are filed in
`system` for a root admin. The converged workflow is `requested` (entry)
→ `approved` | `denied`. Approval is the transition and carries the
admin's chosen payload — `membership` (one `Memberships` row, the only mode
for a role request), `extend_role` (fold the grants into an existing role,
reporting the role's member count in the result and the approval comment),
or `new_role` (mint an exception role named `request:<ticket short id>`
with `origin` = the ticket). A plugin request approves only as
`extend_role` onto its `plugin:<name>` role. Denied writes nothing; every
approval and denial lands in the audit trail. Users request **roles**,
never permissions — a one-off exception becomes a role tagged with its
origin. See [Permissions & scoping](permissions-and-scoping.md) for the
modes and [Plugins](plugins.md) for role templates.

**The two edges of this workflow are not mutations.** A request changes
state only through its approval routes: `POST /accessrequests/approve` or
`POST /accessrequests/deny`, which write the membership, grant or role and
only then move the row. An update that changes `state_id` on a request —
through `updateAccessRequests` or through the generic `updateTickets` —
is **refused**, whoever the caller is and however much `transition` they
hold: the mutation cannot carry the approver's mode and role, so the
ticket would read `approved` while nothing was granted. The refusal names
the routes and files one `denied` `TicketLog` row, like every other
refused move. A request is also filed in one state only: on create the
state the caller names must be the entry, `requested` (naming no state
stamps it). The edges stay in the workflow because the states and their
history use them. Everything else about a request is an ordinary update —
`title`, `grants`, `principal_id` — and naming the stored state is not a
change, so it is allowed.

## Conversations — the chat ticket

**Conversations** is a core typed kind for chat: a standalone chat is a
ticket of this kind, kept in the person's personal group — the anchor's
`@scoped` routing does the isolation. Its columns: `model` (the model id
for the next turn; empty = the configured default), `open_scope` and
`tab_order` (where a client has the session open as a tab — the same
meaning the chat plugin's `ChatSessions` carries), `summary` (compacted
context; empty until a compaction), `source_session_id` (the chat plugin's
`ChatSessions` id this ticket was copied from — a plain column with no
reference, null for a new chat) and `source_created_at` (the copied
session's `created_at`; null for a new chat).

The converged workflow is `idle` (entry) → `running` → `idle`, plus
`idle` → `archived`, `running` → `idle` (Reset) and `archived` → `idle`
(Reopen). Omni seeds it at boot the same way it seeds the AccessRequests
workflow. The `Start turn` (idle → running) and `End turn` (running →
idle) edges belong to `kind:plugin` — the model only ever moves the
ticket — and `Archive` (idle → archived), `Reset` (running → idle) and
`Reopen` (archived → idle) to `kind:human`. Every state is a human turn.
`idle` carries the `is_initial` mark: every state has an incoming edge
(`running → idle` is re-entrant), so the structural rule could never
elect an entry, and the mark is what makes a create that names no state
start in `idle`.

A person crosses `Reset` to free a chat stuck in `running` — the plugin
that started the turn died and never came back to cross `End turn` — and
`Reopen` to bring back an archived chat. `Reset` moves the ticket and
does not stop a running turn: a plugin still streaming keeps writing its
turn row.

Chats and comments are one thing: every message is a `TicketComments` row
(see [Comments](#comments)). A model-written comment also gets one
**TicketCommentTurns** row — the chat facts beside the comment: `role`
(user, assistant, thinking, tool, approval or system), the `turn`
position, `status` (streaming, done, error, stopped), the streaming text
(`draft_body`, `thinking`), the tool facts (`tool_name`, `tool_call_id`,
`tool_args`, `tool_output`, `tool_outcome`, `tool_calls`), the usage and
cost (`input_tokens`, `cached_input_tokens`, `output_tokens`,
`cost_cents`), the model facts (`model`, `tier`, `finish_reason`, `error`),
`request_id` (a plain column naming the chat plugin's `ChatTurnRequests`
row, with no reference), the approval facts (`proposal_id`,
`proposal_name`, `proposal_summary`, `proposal_detail` — the decision is
the comment's `resolution`) and `source_created_at` (the copied message's
original time). `comment_id` is unique: at most one turn row per comment,
and a comment without one is a person's. The table is `@scoped` and
deliberately **not** `@audit` — the streaming turn rewrites `draft_body`
about every 300 ms, and an audited table would stamp a compliance row per
rewrite. Turn rows are written by the plugins that run model turns, each
under its own key; people hold read and subscribe, never write.

Streaming storage leaves exactly two audit rows for a finished reply: the
comment is inserted with an empty body (audit row one), and at the end of
the turn its `body` is written once and `draft_body` cleared in the same
step (audit row two, the last). While the turn streams, the live text
lives in `draft_body` and on the channel `chat.<ticket_id>`; those
rewrites touch only the un-audited turn table. A reader shows `draft_body`
while the turn row's `status` is `streaming` and `body` otherwise, and
orders a thread by `turn` — a copied row keeps its original time in
`source_created_at` for display.

## A templated ticket at a glance

| Field | Meaning |
|---|---|
| **Title** | A one-line summary. Searchable and sortable. (anchor) |
| **State** | Where it sits in its workflow right now. (anchor) |
| **Owner** | Accountable owner; stamped to the creator, can be reassigned. (anchor) |
| **Assignee** | Who's working on it (optional). (anchor) |
| **Description** | The long-form body. Optional. (anchor) |
| **Template** | The ticket type — defines its workflow and its custom fields. |
| **Priority** | `trivial` · `low` · `medium` · `high` · `urgent`. Defaults to `medium`. |
| **Story points** | An optional estimate. Fibonacci is the convention, not a rule. |
| **Start / end date** | When work is scheduled to begin and its due date. |
| **Resolved at** | Set automatically when the ticket reaches a *done* state. |
| **Custom fields** | Everything the template adds — see [Custom fields](#custom-fields). |

Tickets are **group-scoped** (you only see tickets in your groups) and fully
**audited** — every change is recorded with who made it and when.

## Templates — the ticket type

A **template** defines a kind of ticket. Two templates — say *Bug* and *Risk* — can
look completely different because each brings its own:

- **Workflow** — the set of states a ticket of this type moves through, and the
  transitions between them.
- **Custom fields** — extra fields beyond the core (a *Bug* might add
  "Steps to reproduce" and "Severity"; a *Risk* might add "Likelihood" and "Impact").
- **An initial state** — where a new ticket of this type starts.

Templates have a unique name and a description, and they're group-scoped like
tickets. When you file a ticket you pick a template; the ticket is then stamped
into that template's initial state with that template's fields.

## Workflow — the state machine

A template's workflow is a proper **finite state machine**: a set of **states**
connected by **transitions**. A ticket is always in exactly one state, and it can
only move along a transition that leaves its current state.

### States

Each state has a display **name** ("Open", "In Progress", "In Code Review",
"Done"), an optional color for boards, and three classifications:

- **Category** — `open`, `in_progress`, `done`, or `dropped`. This is the *reporting* axis:
  boards group columns by category. `done` means completed; `dropped` means closed without
  implementation (`wont-do`, `duplicate`, `invalid`). You can have many states in one category (three
  different "in progress" states still all roll up as in-progress).
- **State type** — `todo`, `in_progress`, `done`, or `dropped`. This is the
  *lifecycle* axis: whether the work has started and how it ended. A
  `done`- or `dropped`-type state is terminal — no transition leaves it —
  whatever its category.
- **Turn** — `human` or `computer`: whose turn it is while a ticket rests
  here. A computer-turn state answers "what is the computer doing?" with a
  **binding** (see below). `done`/`dropped` rows keep their closer.

Every workflow has exactly one **default state** — where a new ticket starts
when the caller names no other state. The default is stored, not derived:
a template points at it with `TicketTemplates.initial_state_id`, and a
typed kind marks it with `WorkflowStates.is_initial`, converged by the
plugin that owns the kind. A kind with no marked state falls back to the
structural rule: the one state no transition leads into. (The retired
`kind` tag — `initial`/`human`/`plugin`/`terminal` — used to mark this;
`internal/ticketmigrate` backfilled `state_type`/`turn` from it before
the column was dropped.)

### State bindings

A computer state carries a binding: the `handler` (a reverse-RPC name,
e.g. `mci.bugs.fix`) expected to do the state's work, an `outcome_routes`
map (outcome → state name, e.g. `{proposed: fix_proposed}`), and budgets
(`rpc_timeout_secs`, `completion_timeout_secs`, `max_attempts`,
`sweep_interval_secs`). The binding is mandatory — a computer state with
no handler is a converge-time error — except on terminal states, which a
reconciler closes and nobody works. The row also names the executor and
model the owner plugin runs the handler through. Both are opaque to the
server; the owner plugin owns their vocabulary and validates them.

The binding declares intent; it does not lock. Any plugin holding the
grants may still act (permissions and the move rules below are the gate),
and concurrent movers serialize on the FSM itself: the server writes a move
only if the ticket is still in the state it checked, so the first wins and
the rest are refused with "moved since it was read". The
bound plugin subscribes, claims each entry durably, works, and moves along
a declared outcome edge; a reconciliation sweep catches entries missed
while it was down and parks tickets that overstay `completion_timeout`.
The runner reacts to `tickets.inserted` as well as `tickets.updated`, so a
ticket created directly in a bound state is picked up at once, the same way
as one moved into it, without waiting for the next sweep.
`mci bindings` reports live bindings, handler registration, and recent
moves by anyone else.

A handler that cannot start — no memory for a build, no free slot, an
expired credential, a usage limit that resets in an hour — answers "not
now" by returning `Defer(until, reason)` instead of an outcome or an
error. The claim's attempts are unchanged, the ticket does not move, and
no TicketLog row is written; the claim waits as `deferred` and the handler
runs again at the first sweep or event at or after `until`, so the real
granularity is the state's sweep interval. Waiting is not residence: a
deferred claim is never failed for overstaying, however long it waits.
A deferred ticket is retried at the first event or sweep after its time,
so a state that defers often wants a short sweep interval.

When attempts run out the claim goes `dead` and, by default, the ticket
parks in its computer state for a person to move. `OnFailure` names a
state of the same workflow to move to instead: the runner crosses an
existing transition from the bound state, writes one TicketLog row of
kind `error` and status `failed` (the edge's name, both state ids, a
message carrying the last error, and the handler, the state, the attempts
and the generation), resets the lineage, and then pages the operator as
usual. When the move cannot be made — no such transition, or the server
refuses it — the ticket parks in place and the operator is still paged.

A runner works `Concurrency` tickets at once (default 1). Events and the
sweep hand ticket ids to a pool of that many workers and return without
waiting for the handler; each worker runs the entry point. A ticket
already being handled in this process is not started again. When every
worker is busy, neither waits: an event's ticket, and the sweep's rows from
the one where
the pool was full, are kept in order, once each, and a worker that
finishes starts the first of them. A full pool loses no offer. Before bug
0109e699 they were dropped, and since a deferral with an unchanged reason
writes nothing to the ticket, the listing order never changed and a sweep
that stopped at a full pool stopped before the same rows every tick.

While the handler runs, the runner renews the claim every third of the
lease, so a live claim is never adopted mid-run and a second trigger for
the same ticket does not start a second handler. When the claim is no
longer ours — completed, failed, reset, or adopted by another owner —
the handler's context is cancelled and its result is discarded with no
move, no `Fail`, and no `Complete`. A plugin no longer needs to set the
lease equal to the completion timeout to avoid double execution; keep
the lease short for fast crash recovery and let renewal hold the claim.

The handler's context ends `completion_timeout` after the claim was
taken. A handler that returns because of it has its claim failed once
with `completion timeout after <duration>`, spending an attempt as any
handler error does; a handler that ignores cancellation is not killed,
but its eventual result is discarded the same way. A `Defer` returned
after the deadline counts as the timeout, not as a deferral.

The sweep lists tickets in the bound state oldest update first, so a
backlog larger than the sweep limit drains from the front. Every listed
row is offered on every tick: a row the pool cannot take now waits for the
next free worker, so a deferred ticket is handed to its handler on the
first tick after its time has passed.

`Assignee` narrows a binding to one user id: when set, the runner handles
a ticket only if it is assigned to that user or has no assignee, and skips
every ticket assigned to anyone else. The sweep asks the server only for
those tickets (the state's assignee is that user or null), so other
people's tickets do not use up the sweep limit. A skipped ticket leaves no
trace: the runner writes no marks row, takes no claim, spends no attempt,
writes no TicketLog row, and calls neither the handler nor `OnExhausted`.
A ticket reassigned while a handler is running is not interrupted; the next
time the runner looks at it, it drops its own claim for the ticket and
skips it. `BoundTicket` carries the ticket's `AssigneeID` and
`OwnerUserID` (empty when the ticket has neither), whether or not
`Assignee` is set.

A bound move is guarded by refetch-and-compare and by a post-move check,
not by a mutation key: the runner refetches the ticket before writing and
writes only if it is still in the bound state, and after the move it
checks that the ticket left. A key that repeats across entries would replay
a stale success, so the move carries none. A state can be entered any
number of times (a later state may send the ticket back), and each entry
moves on its own outcome; only a self-loop outcome consults the TicketLog,
scoped to the entry's generation. A move that does not take spends an
attempt and, after `max_attempts`, parks the ticket and pages the operator.
Other retried mutations can carry `X-Idempotency-Key` to replay the
original result instead of re-applying (see [Plugins](plugins.md)).

### Transitions

A transition is a labeled edge from one state to another. Its **name** is the verb
shown on the button — "Start work", "Request review", "Reopen". Each transition
also carries:

- **Roles** (`roles`, a JSON list of role names) — who may cross the edge. An
  empty list means the edge is not narrowed: anyone holding `transition` on the
  ticket's kind may cross it. A non-empty list narrows it to callers who hold one
  of the named roles. Two entries are reserved and read the caller's account kind
  instead of a membership: `kind:human` and `kind:plugin`. Every other entry is
  the `name` of a `GroupRoles` row, for example `approver` or `plugin:mci`. The
  server does not check that a named role exists: roles are created per group,
  often after the workflow is seeded. The shared `workflow` library carries the
  helpers (`ValidateRoles`, `Admits`, `MayAdmitHuman`). The column is never
  null: a transition created without `roles` stores the empty list.
- **Guard** — an optional predicate that must hold for the transition to be
  crossed (e.g. "assignee is set", "all blocking tickets are done"). It is
  written in the guard grammar (`v2:<json>` for literal comparisons,
  `v3:<json>` when comparing two operands) and the server evaluates it. A guard
  may compare one operand with another, for example `ticket.assigneeId` equal
  to `actor.id`; such a comparison denies when either side is unset.

`roles` replaced three older columns, `actor_kind`, `auto_fire` and
`plugin_user_id`, which are dropped. Boot derives `roles` from the old pair on any
row that still lacks a list before the schema apply that drops them (`plugin`
gives `[kind:plugin]`; `human` with `auto_fire` gives `[kind:human, kind:plugin]`;
otherwise `[kind:human]`). Dropping columns is a destructive schema change, so
boot applies it only with a covering backup or `--allow-destructive`; see
[Schema management](schema-management.md#dropping-the-superseded-transition-columns).

**The server enforces the workflow.** A move is the ordinary update mutation
that changes `state_id` (on the `Tickets` anchor or any ticket kind; a value
equal to the stored one is not a change). After the coarse `transition`
permission on the kind (checked first, and still required), the server applies
five rules. They narrow `transition`; they never grant it.

1. **Same workflow.** The target state belongs to the ticket's workflow: its
   template when the ticket has one, otherwise its kind.
2. **An edge exists.** At least one transition runs from the stored state to the
   target.
3. **The caller is admitted.** The edge's `roles` admit the caller: an empty list
   admits anyone; `kind:human` / `kind:plugin` admit a caller of that account
   kind; any other entry admits a caller who holds a role of that name in the
   ticket's group, an ancestor of it, or the root `system` group (the same reach
   as permission grants). A request with no authenticated user has no kind and no
   roles.
4. **The guard passes.** The edge's guard allows. An empty guard allows. Guard
    operands use the names clients see: `ticket.<GraphQL field name>`
    (`ticket.filePath`, not `ticket.file_path`), `data.*` from the ticket's
    `data` object, `actor.kind` / `actor.id` / `actor.email` / `actor.agent`, `links.*`
    (including `links.blocked_by_open`, the inward `blocks` edges whose source
    is not in a `done` or `dropped` category state). `actor.agent` is the
    agent acting for the caller: the plugin's user id when a plugin relays
    the call under a delegated token, `client:<name>` when an AI client
    (for example Claude Code) is signed in as the person, and empty when
    the person is acting by hand — so "by hand" is `actor.agent` being
    empty. A guard may compare one
   operand with another, for example `ticket.assigneeId` equal to `actor.id`;
   such a comparison denies when either side is unset. `history` is always
   empty, so a guard on it denies. A read failure while building these
   values denies; it never allows.
5. **No trap.** The target is not a non-terminal computer state (`turn =
   computer`, `state_type` not `done` or `dropped`) with an empty `handler`.

When several transitions run between the same two states, the move is allowed
if any one of them passes rules 3 and 4. Every caller — operator or not —
is held to all five rules.

One kind is decided nowhere near the workflow: **accessrequests**. A
request's state changes never arrive as an ordinary update, so an update
that changes `state_id` on one is refused before the five rules are read
— see [AccessRequests](#accessrequests--the-access-ticket). Every other
kind is moved by these rules alone.

The template is resolved whichever mutation moves a templated ticket: the
anchor `updateTickets` and the kind's own `update<Kind>` both check the edge
against the ticket's template. A plugin names itself on an edge with its
`plugin:<name>` role, which clients do not offer to people.

A guard reads the ticket's own kind the same way: its `ticket.*` and `data.*`
operands come from the kind's anchor columns plus the kind's typed columns,
whether the move comes through `updateTickets` or `update<Kind>`. A failure
reading the kind's row denies the move (rule 4, "cannot build guard
context"); it never allows.

A ticket can be **filed into any state of its workflow**: on create only rules 1
and 5 apply, to the state the caller names or to the kind's default state the
server stamps. No edge, role or guard is needed to start somewhere.

The write is conditional on the state that was checked: two movers that both
read state A cannot both succeed. The loser gets "ticket <id> moved since it was
read; nothing was written". Denials and their messages are listed in
[Mutations](mutations.md#moving-a-ticket).

**TicketLog transition rows are the server's.** Every decided move writes one
`TicketLog` row of kind `transition`: `ok` after the write, with the transition's
name, the from and to states, the caller as `actor_id`, and "moved to <state> via
<transition>"; or `denied`, with the from and to states, the denial as the
message, and `data.guard_result` when a guard denied. When an agent acted
for the caller, `data.agent` holds it (the plugin's user id, or
`client:<name>` for an AI client); a move by hand has no `agent` key. The log is best-effort: a
failed log write never changes the outcome. Filing a ticket writes no row.

**Row rules.** The server validates workflow rows when they are written, in a
built-in hook (see [Hooks & lifecycle](hooks-and-lifecycle.md)):

- A state name is unique within its kind (`ticket_kind`) and within its template
  (`template_id`); a transition is unique per (from, to, name). Boot renames
  existing duplicates to `<name> (duplicate <id prefix>)`, keeping the oldest and
  deleting nothing.
- A transition's two states must exist and belong to the same workflow (the same
  kind, or the same template). A transition from a state to itself is allowed.
- A non-empty guard must parse; the canonical text is what is stored.
- `roles`, when carried, must be a list of non-empty, trimmed, distinct names, and
  a `kind:` entry must be `kind:human` or `kind:plugin`.
- Every value in a state's `outcome_routes` must be the id or the name of a state
  in the same workflow (the state itself counts); keys are non-empty.
- A template's `initial_state_id`, when set, must be a state of that template.
- The timeout and attempt columns on a state (`rpc_timeout_secs`,
  `completion_timeout_secs`, `max_attempts`, `sweep_interval_secs`) are `>= 0` when
  present.

Transitions may leave `done` and `dropped` states: people change their minds. A
computer state is not required to have a handler at write time, since plugins
create the state and bind it in a second write; until it is bound, rule 5 keeps
tickets out of it.

Because the workflow is data, not code, you design it per template and change it
without redeploying anything.

### Baked-in ticket actions

Three permission actions are baked into the ticket primitive for every
kind, typed and templated alike:

| Action | Required when an update changes |
|---|---|
| `transition` | `state_id` |
| `assign` | `assignee_id` |
| `change_owner` | `owner_user_id` |

They authorize on the same resource a write of that ticket uses — the
kind's lower-cased name, so roles say `transition bugs` or
`assign tasks`. Two extra rules sit on `change_owner`. Changing a
ticket's owner needs the person themself: an update that changes
`owner_user_id` is refused unless the caller is a human acting by hand
(`Kind` is `human` and `Agent()` is empty) — an agent or a plugin
cannot do it, whatever the person it acts for may do — and the
`change_owner` permission still applies. And naming another owner at
filing needs `change_owner` too: a create whose input names an
`ownerUserId` other than the caller's own user id needs `change_owner`
on the kind at the ticket's group, for every caller; a create with no
owner, or with the caller as owner, is unchanged (under a delegated
token the caller is the person, so a plugin filing for the person who
asked needs nothing new). `transition` is necessary for a move and no longer
sufficient: anything finer — which edges exist, who may cross a particular
edge, and under what condition — stays on the workflow and is enforced by the
server through the move rules above (the edge's `roles` and its guard). See
[Permissions & scoping](permissions-and-scoping.md) for the column-to-action
rule.

## Custom fields

Beyond the core fields, a template adds its own. Each custom field has a **name**, a
**type** (`text`, `int`, `decimal`, `bool`, `timestamptz`, `enum`, or `uuid`),
whether it's **required**, an optional **default**, and a **display order**. An
`enum` field carries its allowed values.

These values live in the ticket's structured `data`. It reads like free-form
"extra data," but it isn't a free-for-all: the template's field definitions give it
a schema, so a *Severity* enum only accepts its declared options and a required
field can't be left blank. You get per-type custom fields without a schema
migration — define the field on the template and every ticket of that type gains
it.

> When a template's fields change, a snapshot of a ticket's data is recorded so the
> older shape isn't lost.

## Hierarchy — epics, stories, subtasks

Tickets nest. A ticket can have a **parent**, so an epic contains stories and a
story contains subtasks, to any depth. The hierarchy is tracked as a materialized
path, which makes "everything under this epic" a single efficient query — roll-ups,
progress bars, and subtree moves all fall out of it.

## Links between tickets

Separate from the parent/child hierarchy, tickets relate to each other through
**links**. One kind is stored per relationship; the inward side is derived in
code (`workflow.LinkKinds`):

| kind | outward | inward (derived ref) |
|---|---|---|
| `relates_to` | relates to | relates to (`relates_to`, symmetric) |
| `blocks` | blocks | is blocked by (`blocked_by`) |
| `validates` | validates | is validated by (`validated_by`) |
| `mitigates` | mitigates | is mitigated by (`mitigated_by`) |
| `duplicates` | duplicates | is duplicated by (`duplicated_by`) |
| `part_of` | is part of | has part (`has_part`) |

A second parent is a `part_of` link (from = the part, to = the whole);
containment roll-ups count `parent_id` only. Unique `(from, to, kind)`, no
self links. A `links.blocked_by` guard is satisfied by an inward `blocks` edge.

Each link can carry a short note.

## Tags

Tags are free-form labels you attach to a ticket — `regression`, `customer-x`,
`needs-design`. A ticket can have many. They're filterable and sortable, so tags are
the quick, ad-hoc cross-cut that templates and states aren't meant to be.

## Working with tickets

A typical life of a ticket:

1. **File it.** Pick a template; the ticket opens in that template's initial state
   with its custom fields ready. Set a title, priority, and assignee.
2. **Work it.** Fire transitions to move it through the workflow — "Start work" →
   "Request review" → "Merge". The server keeps you honest: it refuses a move
   with no edge, one whose roles you don't hold, or one whose guard fails (you
   can't "Request review" without an assignee, say).
3. **Connect it.** Link it to the tickets it blocks or relates to, tag it, and nest
   it under its epic.
4. **Resolve it.** When it reaches a `done` or `dropped` state it drops off the
   active board — while staying fully searchable and audited.

## Querying and boards

Because every meaningful attribute is filterable, you can slice tickets however you
work:

- **Boards** group by state category (`open` / `in_progress` / `done` / `dropped`), so a
  template's states render as columns automatically.
- **Filters** combine assignee, priority, state, tags, dates, and any custom field.
- **Hierarchy** lets you scope a view to one epic's subtree.

## Automation

Workflows aren't only for people. A plugin moves a ticket the same way a person
does — with the ordinary update mutation — and the server holds it to the same
move rules. An edge whose `roles` admit `kind:plugin` (or a role the plugin's
account holds) is one a plugin may cross. That's how a ticket advances: a CI
plugin moves a ticket to "Merged" when its pull request lands, a timer plugin
escalates a `high`-priority ticket that's sat untouched, a deploy plugin closes
everything in a shipped release. The workflow stays declarative; the smarts live
in the plugin.

Nothing fires on its own. The server never moves a ticket because a guard became
true; some caller always makes the move, and the server decides whether it may.
Computer states name their automation explicitly via
[state bindings](#state-bindings): the bound plugin does the work and moves the
ticket along an outcome edge, and the server refuses that move like any other if
the plugin may not make it. Stuck handling belongs to the bound plugin's sweep;
every bound state should also offer a human cancel edge so an operator always
has a lawful path out.

---

## Comments

`TicketComments` is the discussion on a ticket. A comment is a row, and every
general fact about it is a typed column or a core table. The table has no jsonb
column; a new fact about a comment gets a column of its own.

- **Thread.** `parent_id` names the comment this one replies to. A hook refuses
  a parent on another ticket. A comment has been edited when
  `updated_at > created_at`; there is no edited column. Only a write to `body`
  moves a comment's `updated_at`: resolving a comment is not an edit.
- **Audience.** `audience` is `group` (default, a staff note) or `external`
  (a message to the customer). A `group` comment carries `audience_group_id`:
  the engine stamps the ticket's `group_id` when it is omitted, and refuses a
  group that is neither the ticket's group nor beneath it (`Groups.path`). An
  `external` comment carries no group; naming one is refused.
- **Visibility.** Every read path, subscriptions included, is proven on a live
  database by `TestCommentVisibility_Live*` in
  `internal/engine/comment_visibility_integration_test.go`: list, by id,
  filtered list (a ticket's comments; relations run forward only), relation
  hops onto a comment, and `ticketCommentsEvents` delivery of real inserts.
- **Author snapshot.** `author_id` is nullable. An outside author (an email
  contact) is carried as `author_name` and `author_address` with `author_id`
  null; the check `author_id is not null or author_address is not null` keeps
  every comment attributable. The abac marker on `author_id` is unchanged.
- **Resolution.** `resolution` is `resolved`, `accepted` or `rejected`. Setting
  it stamps `resolved_by` (the caller) and `resolved_at`; clearing it clears
  both. A caller cannot name who resolved a comment.
- **Anchors.** `TicketCommentAnchors` (at most one per comment) says what a
  comment points at: `kind` is `quote`, `block`, `document`, `preview`, `board`
  or `widget`. A text quote is `before`/`target`/`after` plus an optional
  `block_hint`; `alt` names the design alternative or board a
  `preview`/`board`/`widget` anchor refers to; `stroke` is the reviewer's SVG
  path and `widget_ids` (space-separated) the widgets it touched, for display.
- **Attachments.** `TicketAttachments.comment_id` shows a file on the comment
  it rode along with; it must name a comment of the same ticket.
- **Mentions.** A body mentions a user with a GLFM link whose destination is
  `user:<uuid>`: `[@Display Name](user:<uuid>)`. On insert and on every body
  update the engine parses the body (`ParseMentions`) and writes a
  `TicketCommentMentions` row for every mentioned user, plugin users
  included (one row per comment and user; rows for mentions no longer
  present are removed). The notice goes only to eligible humans: one
  `Notifications` row per *newly* mentioned user who is an enabled human
  with a membership in the ticket's group and is not the author:
  `scope user`, `severity info`, title
  "<author> mentioned you on <ticket title>", body the first 140 characters of
  the comment, `source "tickets"`, `resource_type "ticketcomments"`,
  `resource_id` the comment id, `action_url
  "#/tickets/<ticket id>/comments/<comment id>"`. Re-saving an unchanged body
  adds nothing. Malformed links (no `@`, not a UUID, unclosed) are plain text.
- **Visibility.** A `group` comment is visible only to a caller with a
  `Memberships` row in `audience_group_id` or in an ancestor of it, and always
  to its author; an `external` comment is visible to anyone who can read the
  ticket. This is a row filter on every read path, not an ABAC rule — see
  [Permissions & scoping](permissions-and-scoping.md#ticketcomments-audience-filter).
- **What plugins may do.** A plugin-kind user posts notes only, with the
  single outside-party exception below; any other external write is refused
  and the refusal says so. An external comment is immutable once inserted — `body`, `audience`,
  `audience_group_id`, `parent_id` and the author columns cannot change; the
  resolution columns can.
- A plugin-kind user may also insert an outside party's message as an external
  comment: `author_id` is empty, `author_address` is set, and the stored row's
  `author_id` is null.
- A plugin-kind user can never write an external comment as itself or as a
  user.
- A plugin-kind user can never update an external comment, the resolution
  columns included, nor turn a note into one.
- the refusal says "plugins post notes only".
- **Events.** Inserts, updates and deletes publish `ticketcomments.inserted`
  (etc.) like any table; the mention notices publish `notifications.inserted`.
  Mention sync publishes `ticketcommentmentions.inserted` for each mention
  row it inserts and `ticketcommentmentions.deleted` for each row it removes.
  These are ordinary `@scoped` table events: they need
  `subscribe ticketcommentmentions` and are delivered only to readers of the
  row. A re-save with an unchanged set of mentions publishes none.
- **Legacy rows.** At boot the engine gives every comment written before the
  audience columns existed `audience = group` and its ticket's group
  (`ticketmigrate.BackfillCommentAudience`; idempotent).

The server's own denial comment (a role request carrying deny rules) is a group
note authored by the request's owner and stamped with the request's group.

---

## Proposed — not yet built

The following are natural extensions that the current model doesn't yet cover. They
are written here as intent, not as features you can use today.

- **Attachments.** Files attached directly to a ticket (screenshots, logs, specs),
  backed by the same storage as the rest of the system.
- **Watchers & notifications.** Subscribe to a ticket (or to a saved filter) and get
  notified on state changes, comments, and reassignment. Owners and assignees
  would be watchers by default.
- **Saved views & boards as objects.** Name and share a filtered board, rather than
  rebuilding the filter each time.
- **Sprints / milestones / iterations.** A first-class way to group tickets into a
  time-box and track its burndown, distinct from tags and epics.
- **Time tracking / worklogs.** Logged time against a ticket and its estimate, for
  reporting and capacity planning.
- **SLAs & escalation.** Time-based targets per priority, with automatic escalation
  (a strong fit for a plugin moving tickets along `kind:plugin` edges, above).
- **Recurring tickets.** Templates that spawn a new ticket on a schedule.
- **Bulk actions.** Re-assign, re-tag, or transition many tickets at once.
- **Dependency roll-ups.** Surface "this epic is blocked because a leaf subtask is
  blocked," computed across the link graph and the hierarchy.

## See also

- [Relations & hierarchies](relations-and-hierarchies.md) — how the parent/child
  hierarchy and its materialized path work.
- [Permissions & scoping](permissions-and-scoping.md) — group scoping and the
  attribute-based rules that gate owner/assignee access.
- [Plugins](plugins.md) — where workflow automation lives.
- [Subscriptions & events](subscriptions-and-events.md) — how a board stays live as
  tickets change.
