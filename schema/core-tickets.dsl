# The ticket primitive.
# #
# # A ticket is as much a primitive as a file, a table, or a series: `ticket Foo
# # {}` is a block type the parser knows (it injects the anchor extension
# # column), and gen/ir names the anchor table literally as TicketAnchorTable.
# # The engine has to know these tables for that block type to mean anything,
# # which is what makes them core.
# #
# # Workflow, comments, attachments, links, tags and templates are appendages of
# # the primitive and are core by extension — they are meant to be reused by
# # every kind. TemplateTickets is core for the same reason: it is the generic
# # kind that makes runtime-defined tickets usable with no plugin installed, the
# # primitive's own instance rather than anyone's vocabulary.
# #
# # What is NOT here: typed kinds. `ticket Requirements {}` is vocabulary — it
# # belongs to whoever owns its meaning. See mci.dsl.
# #
# # The ROWS follow the same split as the tables: core ships WorkflowStates, the
# # plugin owning a kind converges the states that kind moves through.
# #
# # WORKFLOW INVARIANT: every ticket kind (typed ticket_kind, or templated
# # template_id) owns a workflow with exactly one default state — the
# # default stamped at creation when the caller names no other state.
# # A template points at its default with
# # TicketTemplates.initial_state_id; a typed kind marks it with
# # WorkflowStates.is_initial; a typed kind with no marked state falls
# # back to the one state no transition leads into.
# # Tickets.state_id must never be null on a live row; creation paths reject
# # a missing workflow rather than file a stateless ticket.
# #
# # The anchor carries title, description, state, owner, assignee, path and
# # parent — every kind inherits them through the flattened read view.

table Tickets {
  id            uuid         pk  default(gen_random_uuid())
  group_id      uuid             ->Groups.id  filter             "Required by @scoped"
  kind          text             filter sort default('ticket')   "Typed-kind discriminator (lower-cased ticket block name); 'ticket' = bare anchor row"
  path          ltree            filter sort                     "Hierarchical path, auto-managed; ONE tree across all kinds"
  parent_id     uuid         ?   ->Tickets.id  filter
  title         text             filter sort
  description   text         ?                  "Long-form body; every kind has one"
  state_id      uuid         ?   ->WorkflowStates.id  filter
  owner_user_id uuid             ->Users.id  filter abac         "Accountable owner; stamped to the creator, can be reassigned"
  assignee_id   uuid         ?   ->Users.id  filter abac         "Who's working on it"

  @audit
  @timestamps
  @scoped
}

ticket TemplateTickets {
  data          jsonb            default('{}')                   "Template-defined ad-hoc fields"
  template_id   uuid         ?   ->TicketTemplates.id  filter
  priority      enum(trivial,low,medium,high,urgent)  default('medium')  filter sort
  story_points  int          ?   filter sort                     "Estimation (Fibonacci is convention, not enforced)"
  start_date    timestamptz  ?   filter sort                     "When work is scheduled to begin"
  end_date      timestamptz  ?   filter sort                     "Due date / target completion"
  resolved_at   timestamptz  ?   filter sort                     "Set when state moves to category=done or dropped"
}

table TicketLinks {
  id              uuid  pk  default(gen_random_uuid())
  group_id        uuid      ->Groups.id  filter                   "Required by @scoped"
  from_ticket_id  uuid      ->Tickets.id  filter  check(from_ticket_id <> to_ticket_id)
  to_ticket_id    uuid      ->Tickets.id  filter
  kind            enum(relates_to,blocks,validates,mitigates,duplicates,part_of)  filter
  note            text  ?

  @audit
  @timestamps
  @scoped
  @unique(from_ticket_id, to_ticket_id, kind)
}

table TicketTags {
  id         uuid  pk  default(gen_random_uuid())
  group_id   uuid      ->Groups.id  filter                       "Required by @scoped"
  ticket_id  uuid      ->Tickets.id  filter
  tag        text      filter sort                                "Tag name"

  @audit
  @timestamps
  @scoped
}

table TicketComments {
  id         uuid  pk  default(gen_random_uuid())
  group_id   uuid      ->Groups.id  filter                        "Required by @scoped"
  ticket_id  uuid      ->Tickets.id  filter
  parent_id  uuid  ?   ->TicketComments.id  filter                "The comment this one replies to; same ticket"
  audience   enum(group,external)  default('group')  filter       "group = staff note; external = visible to anyone who can read the ticket"
  audience_group_id  uuid  ?  ->Groups.id  filter                 "Group a group-audience comment is for; stamped from the ticket, null for external"
  author_id  uuid  ?   ->Users.id  filter abac                    "Human or plugin user who posted; null for an outside author"
  author_name     text  ?                                         "Outside author's display name, when author_id is null"
  author_address  text  ?  check(author_id is not null or author_address is not null)  "Outside author's address (an email contact), when author_id is null"
  body       text                                                 "GLFM; a proposed fix is a ```diff fence"
  resolution   enum(resolved,accepted,rejected)  ?  filter        "Settled state of the comment, when any"
  resolved_by  uuid  ?  ->Users.id  filter                        "Stamped from the caller when resolution is set"
  resolved_at  timestamptz  ?  filter                             "Stamped when resolution is set"

  @audit
  @timestamps
  @scoped
}

table TicketCommentMentions {
  id          uuid  pk  default(gen_random_uuid())
  group_id    uuid      ->Groups.id  filter                       "Required by @scoped"
  comment_id  uuid      ->TicketComments.id  filter
  user_id     uuid      ->Users.id  filter                        "The mentioned user"

  @audit
  @timestamps
  @scoped
  @unique(comment_id, user_id)
}

table TicketCommentAnchors {
  id          uuid  pk  default(gen_random_uuid())
  group_id    uuid      ->Groups.id  filter                       "Required by @scoped"
  comment_id  uuid      ->TicketComments.id  unique filter
  kind        enum(quote,block,document,preview,board,widget)  filter
  block_hint  text  ?
  before      text  ?                                             "Text quote: context before the target"
  target      text  ?                                             "Text quote: the quoted text"
  after       text  ?                                             "Text quote: context after the target"
  alt         text  ?                                             "Design alternative or board a preview/board/widget anchor names"
  stroke      text  ?                                             "SVG path, the reviewer's drawing"
  widget_ids  text  ?                                             "Space-separated widget ids the stroke touched; display only"

  @audit
  @timestamps
  @scoped
}

table TicketAttachments {
  id         uuid  pk  default(gen_random_uuid())
  group_id   uuid      ->Groups.id  filter                        "Required by @scoped"
  ticket_id  uuid      ->Tickets.id  filter
  file_id    uuid      ->Files.id  filter
  kind       text      filter                                     "audio | screenshot | other"
  comment_id uuid  ?   ->TicketComments.id  filter                "The comment this file rode along with; same ticket"

  @audit
  @timestamps
  @scoped
}

table TicketTemplates {
  id                uuid  pk  default(gen_random_uuid())
  group_id          uuid      ->Groups.id  filter                "Required by @scoped"
  name              text      unique filter
  description       text  ?
  initial_state_id  uuid  ?   ->WorkflowStates.id                "Entry state when the template is applied"

  @audit
  @timestamps
  @scoped
}

table TicketTemplateFields {
  id             uuid  pk  default(gen_random_uuid())
  template_id    uuid      ->TicketTemplates.id  filter
  field_name     text      filter                                 "App-side validated unique with template_id"
  field_type     enum(text,int,decimal,bool,timestamptz,enum,uuid)
  required       bool      default(false)
  default_value  text  ?                                          "Serialized form per field_type"
  enum_values    jsonb ?                                          "Array when field_type=enum"
  display_order  int       default(0)  sort

  @audit
  @timestamps
}

table TicketTemplateHistory {
  id             uuid  pk  default(gen_random_uuid())
  group_id       uuid      ->Groups.id  filter                    "Required by @scoped"
  ticket_id      uuid      ->Tickets.id  filter
  template_id    uuid      ->TicketTemplates.id
  data_snapshot  jsonb     default('{}')
  applied_at     timestamptz  default(now()) sort

  @scoped
}

table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  template_id  uuid  ?   ->TicketTemplates.id  filter             "FSM owner for runtime-templated tickets; null for typed kinds"
  ticket_kind  text  ?   filter check((template_id is null) <> (ticket_kind is null))  "FSM owner for build-time ticket kinds (lower-cased kind name); null for templated tickets"
  name         text      filter                                   "Display name, e.g. 'In Code Review'"
  category     enum(open,in_progress,done,dropped)  filter sort           "Reporting category for board grouping"
  state_type   enum(todo,in_progress,done,dropped) ? filter sort           "Lifecycle completeness: todo (not started), in_progress (underway), done (completed), dropped (closed without implementation: wont-do, duplicate, invalid)"
  turn         enum(human,computer) ? filter                       "Whose turn while open: human or computer; done/dropped rows keep their closer"
  description  text  ?
  color        text  ?                                            "UI hex hint, optional"
  handler      text  ?   filter                                   "Bound function for turn=computer states: reverse-RPC handler name, e.g. mci.bugs.fix. Required on computer states (converge-time error otherwise); meaningless elsewhere"
  outcome_routes jsonb ?                                         "Outcome to state-name map for the bound handler"
  executor     text  ?   filter   "Owner-defined executor the bound handler runs through (e.g. opencode, opencode-server, claude, agentloop, local); opaque to the server, validated by the owner plugin; meaningless on human states"
  model        text  ?   filter   "Owner-defined model id for the executor (e.g. opencode-go/muse-spark-1.3-contributor); opaque to the server; empty = the plugin's default"
  level        int   ?   filter validate(gte=1,lte=4)  "Work level a computer state's work asks the owner plugin's scheduler for: 1 one file, 2 several files in one repository, 3 across repositories or judging, 4 planning. Empty = the ticket's own level. Meaningless on human states"
  is_initial   bool  ?   filter   "Marks a typed kind's default state: a ticket of this kind starts here when its create names no state. At most one row per ticket_kind carries it. Unused for templated workflows, which point at their default with TicketTemplates.initial_state_id"
  rpc_timeout_secs        int ?   validate(gte=0)                                   "Budget for one handler call; default 30. Long work uses ack-and-work"
  completion_timeout_secs int ?   validate(gte=0)                                   "Max residence before stuck handling; per binding, not global"
  max_attempts            int ?   validate(gte=0)                                   "Whole-unit retries before parking; 1 = never auto-retry (deploys)"
  sweep_interval_secs     int ?   validate(gte=0)                                   "Bound-plugin re-scan interval; default 120"

  @unique(ticket_kind, name)
  @unique(template_id, name)
  @audit
  @timestamps
}

table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text                                            "Verb shown on the transition button"
  roles           jsonb     default('[]')                         "Role names that may cross this edge; empty = anyone holding transition on the kind; kind:human and kind:plugin read the caller's account kind"
  guard           text  ?                                         "v2 guard predicate (v2:<json>), evaluated server-side via shared workflow lib; empty = no guard. v1 envelopes are history only and deny as unknown version"

  @unique(from_state_id, to_state_id, name)
  @audit
  @timestamps
}

table TicketLog {
  id            uuid  pk  default(gen_random_uuid())
  group_id      uuid      ->Groups.id  filter                    "Required by @scoped"
  ticket_id     uuid      ->Tickets.id  filter
  kind          enum(transition,run,error)  filter sort           "transition = state move attempt; run = AI execution; error = failure with remediation"
  actor_id      uuid  ?   ->Users.id  filter abac                 "Human or plugin user that acted"
  from_state_id uuid  ?   ->WorkflowStates.id
  to_state_id   uuid  ?   ->WorkflowStates.id
  transition    text  ?   filter                                  "Transition name (verb on the button)"
  status        enum(ok,denied,failed)  filter                    "ok = moved/ran; denied = guard/actor blocked, nothing mutated; failed = attempted, errored"
  message       text                                          "Human one-liner; errors carry guard+values+remediation"
  data          jsonb     default('{}')                         "guard_result, model/backend, run_dir, audit_event_id"

  @audit
  @timestamps
  @scoped
}

