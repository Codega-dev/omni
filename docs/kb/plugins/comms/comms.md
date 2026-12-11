# plugins / comms

Part of [plugin context pages](../index.md). The comms plugin owns
conversations that travel as mail: it sends, receives, records who a
mail went to, and files outside parties' replies into tickets as
external comments. Everything about mail is comms' job, written so a
second transport is an adapter rather than a rewrite (see
[Transport seams](#transport-seams)).

It does not own tickets, workflow, or any decision about what a message
*means*. Durable postponement — schedules, retries, digests — belongs in
[relay](../relay/relay.md).

## Tables

Declared in `plugins/comms/comms.dsl` and proposed as the plugin's
schema fragment.

- `CommContacts` — outside parties: `address` (unique), `display_name`,
  `first_seen`, `last_seen`. A contact is **never** a `Users` row; a
  forged `From` cannot bind to a real account because no account is
  created or matched.
- `CommMessages` — the cross-direction log, one row per mail. Beyond
  `message_id`, `mailbox`, `direction` and `ticket_id` it carries
  `comment_id` (the comment the mail became or carried), `contact_id`,
  `from_address`, `subject`, `in_reply_to`, `auth_verdict`
  (`pass|fail|none`), `status` (`received|queued|sent|failed`), `error`,
  `raw_file_id` (the original, a Files row) and `notification_id`
  (mention-mail dedup).
- `CommRecipients` — one row per recipient of an outbound message:
  `message_id`, `kind` (`to|cc|bcc`), `address`. No list column.
- `CommMailboxes` — a polled address with `group_id` (the group it files
  into and the mailbox that group's tickets send from), `ticket_kind`
  (what a new conversation files into), an optional `handler`, an
  `allowlist` and `enabled`.
- `CommTemplates` — stored templates for `comms.send`.

## Handlers

- `comms.send { channel?, to[], cc?, bcc?, subject, text?, body?, html?, inReplyTo?, references? }`
  — answers `{ messageId, accepted }`; `inReplyTo`/`references` thread
  an email under earlier mail. A transient failure is the caller's
  signal to retry.
- `comms.comment.send { commentId, to[], cc[] }` → `{ messageId, status }`.
  Loads the comment, refuses unless `audience = external` (and unless
  the caller belongs to the comment's group), renders the body only
  (GLFM to text and HTML; fence embeds and `{{kind:id}}` sentinels
  dropped; `user:` mention links become display names), subject
  `Re: <ticket title>`, `From` the thread's mailbox (the first message's
  mailbox, else the ticket group's mailbox, else refuse with "no
  mailbox to send from"), `In-Reply-To`/`References` from the thread.
  Records `CommMessages(out, comment_id, status, error)` and the
  recipients. A failed send is recorded as `failed` and returned as an
  error; retry is the same call.
- `comms.conversation.parties { ticketId }` → `{ mailbox, parties[{address, name}] }`
  — the ticket owner's email (when a human) plus every inbound contact
  on the ticket's messages, deduplicated. The composer prefills from it
  and the person edits; comms never adds a hidden recipient.
- `comms.message.raw { messageId }` → `{ fileId }` — the stored
  original, by row id or Message-ID.

Event subscription: `notifications.inserted`, see
[Mention mail](#mention-mail).

## Inbound

Per arriving message: parse; apply `SkipReason` (auto-submitted, own
address, allowlist); apply the per-sender flood cap; read
`Authentication-Results` and record `auth_verdict`; store the original
as a File (`raw_file_id`); upsert the sender into `CommContacts`.

- **Reply** — `In-Reply-To`, or any `References` id, names a known
  message with a ticket. Comms itself inserts the comment: `audience
  external`, `author_id` null, `author_name`/`author_address` from the
  contact, `parent_id` the comment of the message it answers (null when
  that message has none). The engine accepts this insert from the comms
  plugin because the row's author is an outside party (`author_id` null,
  `author_address` set). The body is the text with the signature and
  quoted earlier mail (`>` blocks and the "On … wrote:" lead-in)
  stripped, then escaped so no GLFM fence or `{{…}}` sentinel survives.
  Attachments link with `comment_id`; the message row records
  `comment_id`. **No owner handler is called.**
- **New conversation** — the mailbox's `handler` is called with the
  established body plus `contact: {address, name}`, `authVerdict` and
  `rawFileId`. With no handler the message is logged and skipped:
  generic filing by `ticket_kind` is a later plan.
- **Flood cap** — `COMMS_INBOX_MAX_NEW_PER_SENDER_HOUR` (default 20,
  counted in memory per sender); over the cap a message is skipped with a
  log line and not filed.

### The untrusted-mail posture

Mail is content from outside the trust boundary and is treated as such.

- The verdict reads only the `Authentication-Results` header stamped by
  the configured trusted authserv-id (`COMMS_AUTHSERV_ID`); a header
  from any other server is the sender's claim and is ignored. Empty
  setting means every message is `none`.
- A message with `auth_verdict = fail` **still files** — dropping it
  would hide a real customer behind a misconfigured DKIM record — and
  the verdict rides on the message row so the widget can flag the
  comment. Comms sends no auto-reply of any kind to it.
- Nothing in comms acts on a verb from mail. Approve-by-email and the
  like are not honoured: a mail is a comment, never a command.
- Senders are contacts, not users; the body is escaped inert; originals
  and attachments are virus-scanned before they are stored.

## Mention mail

On `notifications.inserted` for a row whose `resource_type` is
`ticketcomments`, the recipient (a human, enabled, with an email) gets
one mail: subject the notice title, body the notice body plus the app
link (`COMMS_APP_URL` + the notice's action link). A
`CommMessages(out, notification_id)` row is written before the send and
a row for that notification suppresses any repeat, so a redelivered
event sends nothing; only a `failed` row is retried.

## Transport seams

Email is the only transport built. Two interfaces are what a second
transport implements:

- **Outbound** — `channel.Router` (`internal/channel`): a backend takes
  a `channel.Outgoing` (recipients, subject, text, optional template)
  and returns a provider message id. That id becomes the
  `CommMessages.message_id` and must be stable and unique. Email's
  threading headers (`In-Reply-To`, `References`) are the shape a
  backend must map onto its own threading, and recipients are recorded
  as `CommRecipients` rows of kind `to|cc|bcc`.
- **Inbound** — `inbound.Source` (`internal/inbound`): `Fetch` returns
  raw messages with a cursor, `MarkSeen` advances it only after the
  message is filed. A source must supply a unique message id (a stable
  content hash when the transport has none), the id it answers
  (`InReplyTo`) and any earlier ids in the thread (`References`), a
  sender address and display name, and the transport's authentication
  verdict as `Authentication-Results`-shaped text.

Everything above those interfaces — contacts, threading, the verdict,
reply-as-comment, flood cap — is transport-neutral.

## Settings

All settings come from the ini (`configs/comms-plugin.ini`) and the
secrets file; none is read from the environment. Beyond the SMTP, IMAP
and channel settings listed in the plugin README:

| setting | default | meaning |
|---|---|---|
| `COMMS_AUTHSERV_ID` | empty | trusted authserv-id for `Authentication-Results`; empty = verdict `none` |
| `COMMS_INBOX_MAX_NEW_PER_SENDER_HOUR` | 20 | per-sender hourly flood cap |
| `COMMS_INBOX_GROUP_ID` | empty | group the converged mailbox files into |
| `COMMS_INBOX_TICKET_KIND` | empty | what a new conversation files into |
| `COMMS_APP_URL` | empty | base URL for mention-mail links |

## Permissions manifest

What this plugin may touch is declared in
[`plugins/comms/permissions.txt`](../../../../plugins/comms/permissions.txt):
one `<action> <resource>` grant per line, announced at registration and recorded as `declared_permissions`, materialised when an operator approves the AccessRequests ticket the server files (see [Plugins](../../plugins.md) (Permissions)).

## See also

- [Plugins](../../plugins.md) — the plugin model, auth, and the request envelope.
- [relay](../relay/relay.md) — durable postponement for anything that must survive a restart.
- [ears](../ears/ears.md) — the same capability-not-domain shape, for speech-to-text.

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/comms"}
filter: {"component": {"_in": ["plugins", "plugins/comms"]}}
```
