# Plugin context pages

One page per plugin, one plugin per page. These are the context files for
omni's plugins — the authored source of truth for what each plugin
promises, at the altitude where a refactor doesn't invalidate them. The
author reference (SDK, auth, envelopes, handler modes) lives at
[Plugins](../plugins.md); what follows is the per-plugin contract.

There is no checked-in example plugin: the worked example is generated
by `mci plugin init`, and `plugins/wiki/` is a small real one — a few
handlers, ini, roles, packaging, no tables.

## Products

- **[accounting](accounting/accounting.md)** — the money loop: ledger,
  invoices, reconciliation. On-if-money, `ModeExclusive`.
- **[auth](auth/auth.md)** — identity issuance: OIDC SSO, email OTP, and
  Phase-4 stubs (AD, local passwords, second factors, SAML). `ModeExclusive`.
  See [Identity sources](auth/identity-sources.md) for connection versus
  driver, the connection settings, Vault end to end, and secrets through
  Vault Agent.
- **[chat](chat/chat.md)** — model turns over the plugin's own
  transcript tables, plus `transcribe`: one inline WAV in, one
  transcript out. `ModeExclusive`.
- **[git](git/git.md)** — the git-backed file backend: reads plus draft
  worktrees that merge back. `ModeExclusive`.
- **[comms](comms/comms.md)** — conversations that travel as mail: send,
  poll an inbox, a message log with recipients and verdicts, contacts,
  and replies filed into tickets as external comments.
- **[relay](relay/relay.md)** — durable background work: delayed jobs, cron,
  table-event subscriptions over one at-least-once queue. `ModeExclusive`.
- **[search](search/search.md)** — hybrid retrieval over named collections,
  plus the source model that indexes this knowledge base. `ModeExclusive`.
- **[wiki](wiki/wiki.md)** — GLFM pages over the file store or the git
  plugin; no tables.
- **[warehouse](warehouse/warehouse.md)** — syncs daily metric totals
  into group-scoped tables from configured datasets. `ModeExclusive`.

Every product page ends with its requirements table over the `plugins/<name>`
component tree.
