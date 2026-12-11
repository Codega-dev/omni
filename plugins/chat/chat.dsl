# Chat vocabulary: transcripts and the model turn this plugin serves.
#
# Announced as the fragment proposal in the registration frame; the server
# records it and never applies it. An operator approves it via /schema/apply
# with "chat" as the fragment. Until then the server reports the plugin
# needs-schema. Migration stays the server's job.
#
# The interactive loop runs in the client (garnish); this plugin owns the
# transcript. A turn handler returns at once (a plugin call has a 30-second
# budget) and the work continues in the background: the worker fills the
# assistant's ChatMessages row in place, and @personal delivers that row's
# events to its owner only. The client refetches the row on each event.
#
# Beside the row, the worker publishes stream deltas on chat.<session_id>:
# chunk envelopes {stream_id, seq, delta, done:false} on the same throttle
# as the row rewrites, then a terminal {stream_id, seq, done:true}
# envelope. Every envelope is addressed to the session owner (publish
# recipientID), so the live text rides an ephemeral channel that can be
# addressed to one person, while the row stays the transcript truth.

# One ephemeral channel per chat session: the worker's live deltas for a
# session's streaming turn. Granted access: publishing needs a write grant
# on channel:chat.* (the fragment's approval grants the plugin its own),
# and subscribing needs a subscribe grant (the chat_user role template
# carries it). Per-envelope addressing (recipientID) narrows each event to
# the session owner's subscriptions.
channel chat.* "Live stream deltas for one chat session's turn" {
  access granted
}
#
# A plugin calls omni as itself and bypasses @personal, so every handler
# checks that the session belongs to the caller and stamps user_id itself
# on every row it writes. A client writes attachments on its own user rows
# and open_scope / tab_order on its own sessions; the plugin only reads
# attachments.

table ChatSessions {
  id      uuid  pk  default(gen_random_uuid())
  user_id uuid      ->Users.id filter  "Owner; @personal keys on it"
  title   text  ?               "Display title; empty = untitled"
  model   text  ?               "Model id the last turn used; empty = configured default"
  open_scope text ? filter  "Where a client has this session open as a tab: a client-chosen key such as designer:myproject. Empty or null = not open"
  tab_order  int  ? sort    "Position among the open tabs of open_scope, ascending"

  @timestamps
  @personal(user_id)
}

table ChatMessages {
  id           uuid  pk  default(gen_random_uuid())
  session_id   uuid      ->ChatSessions.id filter  "Owning session; rows read back by seq"
  user_id      uuid      ->Users.id filter  "Owner; @personal keys on it"
  seq          int       filter sort  "Position in the transcript; a new row takes one past the highest"
  role         enum(system,user,assistant,tool)  filter  "OpenAI message role"
  status       enum(streaming,done,error,stopped)  filter default('done')  "Assistant rows stream, then land done, error or stopped; user rows are done at write"
  content      text  ?   "Message text; the worker fills it in place while streaming"
  thinking     text  ?   "Reasoning text streamed alongside content, when the model sends any"
  tool_calls   jsonb ?   "Assistant tool calls as a JSON array of {id, type, function: {name, arguments}}"
  tool_call_id text  ?   "Tool rows carry the id of the call they answer"
  attachments jsonb ?  "User rows only: the files sent with the message, a JSON array of {file_id, name, mime}; file_id is a Files row. Written by the client"
  input_tokens  int  ?   "Prompt tokens the turn consumed, from the stream usage"
  cached_input_tokens int ?  "The part of input_tokens the provider served from its cache"
  output_tokens int  ?   "Completion tokens the turn produced, from the stream usage"
  cost_cents    int  ?   "Priced cost of the turn in USD cents; null when unpriced"
  error        text  ?   "Failure message when status is error, or who interrupted when stopped"
  model        text  ?   "The model id this assistant row's turn ran on; written when the row is created"
  tier         text  ?   "Empty for the default seat, strong for the strong seat; written with model"
  request_id   uuid  ?   ->ChatTurnRequests.id  "What was sent with this turn besides the transcript"
  finish_reason text ?   "The provider's finish reason for a finished assistant row (stop, tool_calls, length, ...)"
  outcome      enum(ok,error,declined)  ?  "Tool rows only; how the call ended. Written by the client"

  @timestamps
  @personal(user_id)
}

# What a turn sent the model besides the transcript: the configured system
# prompt, the turn's own system text, the tool definitions and the
# reasoning effort. It exists so a stored turn can be replayed and so rows
# collected under one tool list can be told from rows collected under
# another. Only the plugin writes it; a client is granted nothing on it.
# A turn whose request equals an earlier one of the same person reuses
# that person's row with the same digest. There is no unique constraint:
# two rows with one digest (a race between two turns) are harmless, and
# readers group by digest.
table ChatTurnRequests {
  id               uuid  pk  default(gen_random_uuid())  "Request record; ChatMessages.request_id points here"
  user_id          uuid      ->Users.id filter  "Owner; @personal keys on it"
  digest           text      filter  "SHA-256 (hex) over the canonical form of the columns below"
  system_prompt    text  ?   "The configured system prompt as sent; empty when none was sent"
  turn_system      text  ?   "The turn's own system text as sent; empty when none was sent"
  tools            jsonb ?   "The tool definitions exactly as sent to the provider, in the order sent"
  tools_digest     text  ?   filter  "SHA-256 (hex) over tools alone; empty when no tools were sent"
  reasoning_effort text  ?   "The reasoning effort sent; empty when the field was not sent"

  @timestamps
  @personal(user_id)
}
