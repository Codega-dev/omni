# Comms vocabulary: the channel log and mailbox routing this plugin owns.
#
# Announced as the fragment proposal in the registration frame; the server
# never applies it until an operator approves via /schema/apply with the
# plugin name as the fragment. Migration stays the server's job.
#
# CommMessages is the cross-direction thread store both halves share:
# outbound rows land on comms.send, inbound rows on the poll loop, and
# ticket linkage lets replies thread for every channel.

table CommMailboxes {
  id        uuid  pk  default(gen_random_uuid())
  address   text      unique filter  "Mailbox address polled (the account itself for IMAP)"
  handler   text  ?   filter  "Owner reverse-RPC route for new conversations, e.g. helpdesk.mail.receive; optional"
  group_id    uuid  ?   ->Groups.id filter  "Group this mailbox files into; also the mailbox a ticket of that group sends from"
  ticket_kind text  ?   "What a new conversation files into (generic filing is a later plan)"
  allowlist jsonb     default('[]')  "Sender addresses allowed; empty = open mailbox"
  enabled   bool      default(true)  filter  "Disabled rows are never polled"

  @timestamps
}

# Outside parties seen in mail. Never a Users row.
table CommContacts {
  id           uuid  pk  default(gen_random_uuid())
  address      text      unique filter
  display_name text  ?
  first_seen   timestamptz  default(now())
  last_seen    timestamptz  default(now())

  @timestamps
}

table CommMessages {
  id         uuid  pk  default(gen_random_uuid())
  message_id text      unique filter  "RFC Message-ID (or the synthetic content hash for senders that omit it)"
  mailbox    text  ?   filter  "Which mailbox saw it; null for outbound-only rows"
  direction  enum(in,out)  filter  "Which way it traveled"
  ticket_id  uuid  ?   filter  "Linked ticket once an owner files or threads it"
  comment_id uuid  ?   ->TicketComments.id filter  "The comment this mail became (inbound reply) or carried (outbound)"
  contact_id uuid  ?   ->CommContacts.id filter  "The outside party: sender of an inbound mail"
  from_address text ?  "Envelope-visible From address as parsed"
  subject    text  ?
  in_reply_to text ?   "In-Reply-To header as received or sent"
  auth_verdict enum(pass, fail, none) default('none') filter  "Reading of the trusted Authentication-Results header; none when unconfigured or absent"
  status     enum(received, queued, sent, failed) default('received') filter
  error      text  ?   "Why a send failed"
  raw_file_id uuid ?   ->Files.id  "The original message as stored"
  notification_id uuid ? ->Notifications.id filter  "Mention mail dedup: one mail per notification"

  @timestamps
}

# One row per recipient of an outbound message; no list column.
table CommRecipients {
  id         uuid  pk  default(gen_random_uuid())
  message_id uuid      ->CommMessages.id filter
  kind       enum(to, cc, bcc)
  address    text

  @timestamps
}

# Stored templates rendered with the call's vars (missing vars fail
# closed, never half-render). Products insert rows through the public
# API; converge seeds none — the catalog grows with its users.
table CommTemplates {
  id       uuid  pk  default(gen_random_uuid())
  name     text      unique filter  "Template key callers name in template"
  subject  text      "Subject with {{.var}} holes (email; ignored by phone channels)"
  text     text      "Body with {{.var}} holes"

  @timestamps
}
