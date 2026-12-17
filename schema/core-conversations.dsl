# The Conversations ticket and the chat facts a model-written comment
# carries.
#
# Chats and comments are one thing: every message is a TicketComments row,
# and a model-written comment also gets one TicketCommentTurns row of chat
# facts. Those facts belong to core, because any ticket's thread can hold a
# model's reply. A standalone chat is a ticket of the Conversations kind,
# kept in the person's personal group; the chat plugin implements the
# streaming workflow on top (see docs/kb/tickets.md).
#
# What is NOT here: the Chats and CommentDetails blocks mci's fragment
# declares. A fragment that declares a block takes it from its owner, so
# core declares neither name.

ticket Conversations {
  model             text         ?                "The model id for the next turn; empty = the configured default"
  open_scope        text         ?  filter        "Where a client has this session open as a tab: a client-chosen key such as designer:myproject. Empty or null = not open"
  tab_order         int          ?  sort          "Position among the open tabs of open_scope, ascending"
  summary           text         ?                "Compacted context; empty until a compaction"
  source_session_id uuid         ?  unique filter "The chat plugin's ChatSessions id this ticket was copied from; a plain column with no reference, null for a new chat"
  source_created_at timestamptz  ?                "The copied session's created_at; null for a new chat"
}

# One row per model or chat comment: the chat facts beside the comment.
# Deliberately NOT @audit: about every 300 ms the streaming turn rewrites
# draft_body and thinking, and an audited table would stamp a compliance
# row per rewrite. The audit trail keeps the two rows that matter — the
# comment's empty-body insert and its one final body write (TicketComments
# is @audit); this table is the live working set. Turn rows are written
# by the plugins that run model turns, each under its own key; people
# hold read and subscribe, never write.
table TicketCommentTurns {
  id                    uuid  pk  default(gen_random_uuid())             "Turn row id"
  group_id              uuid      ->Groups.id  filter                    "Required by @scoped"
  comment_id            uuid      ->TicketComments.id  unique filter     "The comment this turn row belongs to; at most one row per comment"
  ticket_id             uuid      ->Tickets.id  filter                   "The ticket the comment sits on"

  role                  enum(user,assistant,thinking,tool,approval,system)  filter  "Whose message this is"
  turn                  int          sort                                "Position in the thread; a thread is ordered by it"
  status                enum(streaming,done,error,stopped)  filter       "Where the turn is: streaming, done, error or stopped"

  draft_body            text  ?                                          "The live text while streaming, cleared when the body is written"
  thinking              text  ?                                          "Reasoning text streamed alongside the draft, when the model sends any"

  tool_name             text  ?                                          "The tool a tool row calls"
  tool_call_id          text  ?                                          "The id of the call this row answers"
  tool_args             jsonb  ?                                         "The call arguments as JSON"
  tool_output           text  ?                                          "The tool's output; truncated by the writer"
  tool_outcome          enum(running,ok,error,declined)  ?  filter       "How the call ended"
  tool_calls            jsonb  ?                                         "An assistant comment's calls, as a JSON array"

  input_tokens          int  ?                                           "Prompt tokens the turn consumed, from the stream usage"
  cached_input_tokens   int  ?                                           "The part of input_tokens the provider served from its cache"
  output_tokens         int  ?                                           "Completion tokens the turn produced, from the stream usage"
  cost_cents            int  ?                                           "Priced cost of the turn in USD cents; null when unpriced"

  model                 text  ?                                          "The model id this turn ran on"
  tier                  text  ?                                          "The seat tier the turn ran on; empty for the default seat"
  finish_reason         text  ?                                          "The provider's finish reason for a finished turn (stop, tool_calls, length, ...)"
  error                 text  ?                                          "Failure message when status is error"

  request_id            uuid  ?                                          "The chat plugin's ChatTurnRequests row this turn sent; a plain column with no reference"

  proposal_id           text  ?                                          "The approval proposal this row is about"
  proposal_name         text  ?                                          "The proposal's name"
  proposal_summary      text  ?                                          "The proposal's one-line summary"
  proposal_detail       text  ?                                          "The proposal's detail; the decision is the comment's resolution"

  source_created_at     timestamptz  ?                                   "The copied message's original time; null for a live row"

  @scoped
  @timestamps
}