# comms — communications plugin (email live, sms/whatsapp channel-routed)

SMTP sender plus IMAP inbox polling behind reverse-RPC handlers. Callers
hand it a message; it validates, sends once through the configured
channel, and returns. Outbound email is fully live; sms (Twilio) and
whatsapp (Meta Cloud API) route when their credentials are set, and
report `not configured` otherwise. Stored templates render with the
call's vars (missing vars fail closed). See
[`docs/core-plugins-roadmap.md`](../../docs/core-plugins-roadmap.md)
for where this sits in the pipe (schedules, retries, and digests belong
in the `relay` plugin).

## Handler contract

`comms.send` — reached as `POST /plugin/comms.send` with the same
bearer auth as `/query`.

Request:

```json
{
  "channel": "email",
  "to": ["a@example.com"],
  "cc": ["b@example.com"],
  "bcc": ["hidden@example.com"],
  "subject": "Receipt #42",
  "text": "Thanks for your order.",
  "html": "<p>Thanks for your order.</p>"
}
```

- `channel` — `email` (default), `sms`, or `whatsapp`. Anything else is
  rejected. sms/whatsapp require their credentials (below); without them
  the call fails naming the channel.
- `to` / `cc` / `bcc` — at least one non-blank address total. Email
  addresses parse (`net/mail`); phone channels take one E.164 number
  each (`+` + 7-15 digits) and exactly one recipient per call — the
  provider APIs are single-target, and one-target-per-call bounds the
  cost of a compromised key. Total capped by `COMMS_MAX_RECIPIENTS`.
  Bcc rides the SMTP envelope only, never the headers.
- `subject` — required unless a template renders it.
- `text` / `body` (alias) / `html` — at least one non-blank unless a
  template renders the body. Text-only and HTML-only go out single-part;
  both together go out as `multipart/alternative`.
- `template` — stored template name rendered with `vars` (missing names
  and missing vars fail closed, never half-rendered). Templates live in
  the `CommTemplates` table; converge seeds none.

Response:

```json
{ "messageId": "<9f2c…@mail.example.com>", "accepted": 3 }
```

`accepted` counts to + cc + bcc. `messageId` matches the `Message-ID`
header on the wire.

Error catalog (all transient unless noted — the caller retries the same
body; the plugin remembers nothing either way):

| condition | message contains |
|---|---|
| malformed JSON | `malformed request` |
| no recipients | `at least one recipient` |
| bad address | `invalid address "<addr>"` |
| over cap | `exceeds the limit of` |
| blank subject (no template) | `subject is required` |
| blank body (no template) | `a body (text or html) is required` |
| unknown channel | `unsupported channel` |
| unconfigured channel | `is not configured` |
| unknown template | `unknown template` |
| missing template var | `template body` / `template subject` |
| relay dial/auth/rcpt/data failure | passed through verbatim (e.g. `dial`, `auth`, `rcpt`) |
| provider failure (sms/whatsapp) | `sms:` / `whatsapp:` + status and body |

## Configuration

Loaded from `/etc/omni/comms-plugin.ini` (production) or the dev
fallback, then `.env`, then real environment (highest priority). Every
field is `RestartRequired: true` — the dialer builds once at startup,
so a config set needs the Kill/restart flow below.

| variable | type | required | default | notes |
|---|---|---|---|---|
| `COMMS_SMTP_HOST` | string | yes | — | relay hostname; absent → `needs-configuration` |
| `COMMS_SMTP_PORT` | int | no | `587` | 1–65535; `465` pairs with `COMMS_USE_STARTTLS=false` |
| `COMMS_SMTP_USERNAME` | string | no | `""` | empty = no auth |
| `COMMS_SMTP_PASSWORD` | secret | no | `""` | never echoed; never in the ini — see Ops |
| `COMMS_FROM_ADDRESS` | string | yes | — | envelope + header `From`; absent/invalid → `needs-configuration` |
| `COMMS_FROM_NAME` | string | no | `""` | `From` display name |
| `COMMS_MAX_RECIPIENTS` | int | no | `50` | per-call cap across to/cc/bcc |
| `COMMS_USE_STARTTLS` | bool | no | `true` | on: plain dial + STARTTLS (587/25); off: implicit TLS on connect (465) |

Unparsable values (bad port, non-positive cap, non-bool flag) report as
`needs-configuration` with the variable named — same as a missing one.

| `COMMS_TWILIO_SID` | string | no | `""` | Twilio SID; empty leaves `sms` unconfigured |
| `COMMS_TWILIO_TOKEN` | secret | no | `""` | Twilio token; secrets file only |
| `COMMS_TWILIO_FROM` | string | no | `""` | E.164 sender number |
| `COMMS_WHATSAPP_PHONE_ID` | string | no | `""` | Meta phone number ID; empty leaves `whatsapp` unconfigured |
| `COMMS_WHATSAPP_TOKEN` | secret | no | `""` | Meta access token; secrets file only |
| `COMMS_IMAP_HOST` | string | no | `""` | IMAP hostname; empty leaves the inbox dormant (sends unaffected) |
| `COMMS_IMAP_PORT` | int | no | `993` | 993 pairs with TLS on; 143/587 with it off |
| `COMMS_IMAP_USER` / `COMMS_IMAP_PASSWORD` | string/secret | with host | — | inbox credentials; password via secrets file |
| `COMMS_IMAP_TLS` | bool | no | `port==993` | implicit TLS on connect vs STARTTLS upgrade |
| `COMMS_INBOX_ADDRESS` | string | no | IMAP user | address polled, defaulting to the account |
| `COMMS_INBOX_HANDLER` | string | no | `helpdesk.mail.receive` | owner route arrivals call |
| `COMMS_INBOX_POLL_SECS` | int | no | `60` | poll interval, minimum 10 |
| `COMMS_CLAMSCAN_BIN` | string | no | `clamscan` | scanner binary override for tests and nonstandard layouts |

Conversation settings (ini only, never the environment; restart to apply):

| variable | type | default | notes |
|---|---|---|---|
| `COMMS_AUTHSERV_ID` | string | `""` | authserv-id of the receiving server whose `Authentication-Results` header is trusted; empty reads every message's verdict as `none` |
| `COMMS_INBOX_MAX_NEW_PER_SENDER_HOUR` | int | `20` | per-sender hourly flood cap; over it a message is skipped with a log line |
| `COMMS_INBOX_GROUP_ID` | uuid | `""` | group the converged mailbox row files into (fills the row only when empty) |
| `COMMS_INBOX_TICKET_KIND` | string | `""` | what a new conversation files into; with no handler a new conversation is logged and skipped |
| `COMMS_APP_URL` | string | `""` | base URL for the app link in mention mail |

## Conversations

Mail is a conversation log (`CommMessages`, `CommRecipients`,
`CommContacts`); see `docs/kb/plugins/comms/comms.md` for the model.

- `comms.comment.send { commentId, to[], cc[] }` → `{ messageId, status }`
  — sends an `external` comment as mail from the thread's mailbox,
  threaded with `In-Reply-To`/`References`. Refuses a non-external
  comment and a ticket with no mailbox ("no mailbox to send from").
- `comms.conversation.parties { ticketId }` → `{ mailbox, parties[] }` —
  the owner's email plus inbound contacts, deduplicated.
- `comms.message.raw { messageId }` → `{ fileId }` — the stored original.
- `comms.send` also accepts `inReplyTo` and `references[]`.

## Inbox

One converged `CommMailboxes` row maps the polled address to its group
and, optionally, an owner route for new conversations. Each tick fetches
UNSEEN, parses, applies loop suppression (own address, `Auto-Submitted`,
allowlist) and the flood cap, records the `Authentication-Results`
verdict (trusted authserv-id only), stores the original as a File, and
upserts the sender as a `CommContacts` row. A message whose
`In-Reply-To` or any `References` id names a known message becomes an
external comment written by comms itself (no owner call); anything else
is a new conversation handed to the owner route with `contact`,
`authVerdict` and `rawFileId`. Seen advances only on success. A
Hostname-unset plugin skips all of this and still sends.

Mention mail: a `notifications.inserted` event for a `ticketcomments`
notice mails the recipient once (human, enabled, with an email).

## Attachments + antivirus

Each message's files extract in the parse walk (inline images count as
evidence; HTML alternatives are skipped): 10MB a part, 25MB and 10
parts a mail, over-cap parts becoming visible skip notes. Executable
types are refused without scanning; zip encryption bits are checked
with the stdlib reader (encrypted → note-only).

The rest scan in **one fork-per-scan clamscan batch per tick** —
`prlimit --as=1g` caps address space, context bounds wall clock, and
`--fail-if-cvd-older-than=7` fails closed on stale signatures. Zero
idle RAM by design (no clamd); the ~18s database load amortizes across
the batch in a background loop nobody watches. Clean verdicts upload
(content-hash filenames dedup) and ride to the owner for linking;
infections and failures become body notes, and a scanner failure leaves
the message unseen for retry.

Ops: RPM requires `clamav` + `clamav-update`; enable the freshclam
timer. `COMMS_CLAMSCAN_BIN` overrides the binary path. Live check:
send the EICAR test string through and expect a `blocked:
Eicar-Test-Signature` note (never commit EICAR to the repo — dev
machines with resident AV will quarantine the checkout).

## Running it (dev)

The plugin is its own module (`example.com/omni-plugin-comms`,
stdlib-only). Its config paths resolve from the working directory, so
run from `plugins/comms/`. Configuration comes from the ini only — put
the overrides in the gitignored `configs/comms-plugin.local.ini`
(environment variables are ignored):

```ini
OMNI_ENDPOINT = http://localhost:8080/query
COMMS_SMTP_HOST = localhost
COMMS_SMTP_PORT = 1025
COMMS_FROM_ADDRESS = comms@example.com
```

```sh
cd plugins/comms
go run .
```

(A plaintext dev relay such as MailHog on `:1025` works with the
defaults when no username is set — there is nothing to upgrade and no
credentials to protect. Set a username and the plugin refuses to
authenticate unless the relay advertises STARTTLS.)

Without `COMMS_SMTP_HOST`/`COMMS_FROM_ADDRESS` the process still
starts and registers — with no handlers and status
`needs-configuration` plus the reason on its registration row.

## Ops (production)

- Unit `omni-comms-plugin.service` runs as `omni-comms`, static
  (started by `omni-provision` from the roster drop-in
  `packaging/plugins.d/comms.json`), `Restart=on-failure`.
- The password is read from `/etc/omni/comms-plugin.secrets`
  (`COMMS_SMTP_PASSWORD=…`, `0600`) — never the ini file, never the
  environment, never the log.
- Delivery history lives in structured logs (`journalctl -fu
  omni-comms-plugin`): every send logs the message id, recipient
  count, and the server-vouched caller identity (email/user id) — never
  the body. A compromised key spraying mail traces back to a principal.
- Config change flow: edit on the plugins page (`comms.config.set`
  persists to the ini) → response says restart-required → `POST
  /plugins/kill {"name":"comms"}` → systemd starts a fresh process
  that reads the saved values back.

## Test cases

Automated suite (`cd plugins/comms && go test ./...` — offline, no
relay ever):

- `TestSend_DeliversToAllFields` — to/cc/bcc envelope, `{messageId,
  accepted}`, reported id equals the sent header, configured `From`.
- `TestSend_Validation` — no recipients, blank recipients, bad `to`,
  bad `cc`, over cap, empty subject, empty body, `sms` channel,
  `template` set. Each must fail before touching the sender.
- `TestSend_AcceptsLongTermShapes` — explicit `email` channel, `body`
  alias, html-only, inert `vars`, bcc-only. v1 must not reject the
  forward-compatible surface.
- `TestSend_RejectsMalformedJSON`, `TestSend_SurfacesSenderFailure`
  (cause preserved, no invented id/count), `TestSend_LogsSenderIdentity`
  (context identity, never body).
- `TestBuildMessage_TextAndHTML` — multipart shape, `Message-ID`
  present, Bcc absent from headers, non-ASCII subject encoded.
- `TestLoadSMTPConfig` — each fault names its variable; defaults
  (587 / 50 / STARTTLS) and full custom values parse.
- `TestDeclareConfig_RegistersConfigHandlers` — `comms.send` plus the
  conventional `comms.config.describe/set` register, so the plugins
  page renders the form with zero garnish changes.

Manual cases against dev omni (`KEY` = a bearer key, as for `/query`):

- **TC-1 needs-configuration.** Start with `COMMS_SMTP_HOST` unset.
  Expect: process stays up; registration row shows
  `needs-configuration` naming the variable; `/plugin/comms.send`
  does not route to it.
- **TC-2 ready.** Set host + from, restart. Expect: row shows `ready`.
- **TC-3 config form.** Open the plugins page. Expect: eight fields
  render; `COMMS_SMTP_PASSWORD` shows set/not-set, never a value.
- **TC-4 happy-path send.**
  ```sh
  curl -X POST http://localhost:8080/plugin/comms.send \
    -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
    -d '{"to":["you@example.com"],"subject":"ping","text":"hello"}'
  ```
  Expect `{"messageId":"…","accepted":1}`, the mail arrives, and the
  plugin log shows the id, count 1, and your identity.
- **TC-5 validation.** Repeat TC-4 with `{}` / bad address / 51+
  recipients / blank subject / `"channel":"pigeon"` / unknown `"template"` /
  unconfigured `"channel":"sms"` / `{not json`. Expect each error from the
  catalog above and no mail.
- **TC-6 cc/bcc accounting.** Send with to+cc+bcc; expect `accepted`
  to count all three and Bcc hidden in the received headers.
- **TC-7 config.set + Kill.** Change `COMMS_FROM_NAME` on the page;
  expect restart-required. `POST /plugins/kill {"name":"comms"}`;
  expect systemd to restart it and the new name on the next mail.
- **TC-8 relay failure.** Point the host at a dead port, restart
  (ready — the dialer builds lazily per call), send. Expect a `dial`
  error to the caller, the plugin stays up, and a retry after fixing
  the host succeeds.
