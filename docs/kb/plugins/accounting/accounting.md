# plugins / accounting

Part of [plugin context pages](../index.md). Core, optional, on-if-money:
an official omni plugin that owns the money loop (GL, AP, AR, bank-rec,
statements, multi-currency, expenses) for any instance that touches money,
and is simply absent elsewhere. Not every omni instance uses it; every
instance that does money stuff enables it in the plugins roster. Tax
jurisdiction rule *content* and payroll are explicitly out (see
non-goals).

## Why a plugin, not engine

Money logic is domain semantics (what a "receivable" means, when revenue
is recognized), and domain semantics belong in plugins — the server stores
rows and enforces permissions by shape. The engine owns only what must be
untrusted-proof: the audit trail (plugins emit into it, never write it)
and the permission gates around these tables.

## Vocabulary (proposed, operator-approved via /schema/apply)

`plugins/accounting/accounting.dsl`, announced in the register frame as
the fragment under the plugin's name. Until approved the plugin reports
`needs-schema` (server-side finding, automatic):

- `JournalEntries` — one balanced entry: memo, fiscal period, lines
  (account, debit, credit) as JSONB, optional ticket link. Balance is
  enforced in the handler before write, and re-validated by a CHECK-grade
  convention the server migration blesses, never by trust.
- `CustomerInvoices` — number unique per issuer, issue/due dates,
  currency (ISO 4217), totals, full UBL document JSONB, status
  (`draft|issued|paid|void`). The UBL blob is what `rating-engine`
  produces and AR consumes.

Migration stays the server's job: the plugin ships vocabulary +
converge, never DDL.

## Handler API (v1)

- `ledger.post {memo, period, lines[{account, debit, credit}], key} ->
  {entry_id}` — rejects unbalanced input by name (which line, by how
  much); `key` is the idempotency natural key, re-posting returns the
  original id.
- `ar.invoices.create {number, issuer, issue_date, due_date, currency,
  lines[], ubl?} -> {invoice_id}` — validates totals against lines;
  accepts a caller-supplied UBL document or builds the canonical one
  from lines (billing produces, AR consumes, same document).
- `ar.invoices.get {invoice_id} -> {invoice}` (read path for portals).
- `reconcile.run {account, statement_lines[]} -> {matched, exceptions[]}`
  — rule matching with a human exception list, never silent auto-match
  above a confidence the operator sets.
- v2 (not this build): `ap.bills.*`, `fx.revalue`, `expenses.*`,
  `statements.render` (via the `render` plugin — composes, never
  reimplements PDF).

All handlers idempotent on natural keys — `relay` will drive closes and
dunning through here, and at-least-once delivery is the assumed
transport. All money writes carry actor identity from the vouched
envelope for the audit trail.

## Mode, status, config

- `ModeExclusive` — the ledger has exactly one owner (like git owns its
  repo). A second registrant is either the same identity taking over
  (restart/update, fine) or a different identity being rejected and
  audit-logged.
- Missing base currency or fiscal setup → `RunUnconfigured` with the
  reason on the registration row. A half-open ledger is worse than a
  closed one.
- `DeclareConfig`: `ACCOUNTING_BASE_CURRENCY` (required, ISO 4217),
  `ACCOUNTING_FISCAL_START` (required, MM-DD), `ACCOUNTING_APPROVAL_THRESHOLD`
  (default 1000), `ACCOUNTING_AUTO_MATCH_CONFIDENCE` (default 0.95).
  All `RestartRequired: true`. Secrets: none in v1 (bank-feed and tax-table
  provider keys arrive with those integrations, via systemd drop-ins).
- Registration health carries reconciliation state (unmatched counts,
  aging) so the plugins page shows money-ops status next to config.

## Converge (idempotent seeds, natural keys)

On startup, through the public API only: base currency row, fiscal
calendar for the current year, and the standard account skeleton — all
matched by natural keys and safe to re-run. Never seed demo invoices,
customers, or balances; sample data in a money system is a liability
posing as convenience.

## Tests (no live server, ever)

- Balance rejection table (which line, by how much, in the message).
- Idempotency: re-post with the same key returns the original id, no
  second row (fake store asserting call counts).
- Totals validation: invoice totals must equal lines sum; currency must
  be a known ISO 4217 code.
- Reconcile: confident matches auto-apply, below-threshold lands in
  exceptions, nothing silently matches.
- Config: missing currency/setup registers unconfigured with the reason.

## Packaging (the standard four)

Binary (`omni-accounting-plugin`, own `omni-accounting` user, hardening
flags copied from the other plugin units, `Restart=on-failure`, static unit owned
by the provisioner), vocabulary proposal, identity via loopback
bootstrap, `configs/accounting-plugin.ini` dev fallback, and
`packaging/plugins.d/accounting.json`
(`{"name": "accounting", "package": "omni-accounting-plugin",
"unit": "omni-accounting-plugin.service"}`).

## Verification (in order)

1. `go build`, `go vet`, `go test ./...` in `plugins/accounting/`; full
   omni `go build ./...` stays green (new module must not leak into the
   server's go.mod).
2. Registration shows `needs-schema` before fragment approval, ready
   after — the propose→approve path exercised for real.
3. Config form renders on the plugins page with zero garnish changes; if
   not, the bug is in the schema declaration.
4. `ledger.post` rejects an unbalanced entry naming the line; re-post
   with the same key returns the original id; Kill bounce keeps data
   (systemd restart, idempotent converge).

## Explicit non-goals (fail review if present)

Payroll; tax jurisdiction rule content (tables come from a curated data
process, the plugin only computes from them); billing/pricing logic
(the `billing` plugin's job — the seam is the UBL invoice, full stop);
own audit writes (emit into the engine trail); sample/demo money data.

## Permissions manifest

What this plugin may touch is declared in
[`plugins/accounting/permissions.txt`](../../../../plugins/accounting/permissions.txt):
one `<action> <resource>` grant per line, announced at registration and recorded as `declared_permissions`, materialised when an operator approves the AccessRequests ticket the server files (see [Plugins](../../plugins.md) (Permissions)).

## See also

- [Plugins](../../plugins.md) — the plugin model, auth, and the request envelope.
- [Plugin-owned schema](../../plugin-schema.md) — fragments and the proposal flow.
- [Audit trail](../../audit-trail.md) — the engine trail money movements emit into.

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/accounting"}
filter: {"component": {"_in": ["plugins", "plugins/accounting"]}}
```
