# plugins / relay

Part of [plugin context pages](../index.md). The plugin is the
postponement-and-retry engine: one queue with three triggers — delayed
jobs, cron schedules, and engine table-event subscriptions — because all
three are the same durability primitive (persisted work items,
at-least-once, surviving restarts). It registers reverse-RPC handlers with
the omni server (`ModeExclusive` — exactly one owner of timers) and invokes
target handlers through the `/plugin/<handler>` shim with its own key, the
way search reaches `git.readdir`: the server authenticates relay and
vouches its plugin-kind identity. No plugin ever hand-rolls a pull
loop, a retry ladder, or a delivery log again.

Tickets are the human interface; relay rows are the machine interface.
A durable process gets a ticket holding status, progress, ownership,
and history; relay holds attempts, backoff, and next-fire-time, linked
by `ticket_id`. The domain plugin that created the ticket owns its
semantics — relay never defines workflow, only links and reports.
There is deliberately no DAG engine: tickets are the graph, and
chaining happens by handlers publishing events / updating ticket
state, which relay subscribes to.

## Handlers

- `relay.jobs.enqueue { handler, body?, run_at?, key?, retries?, ticket_id?, quiet? }`
  — persist a job; `retries: N` budgets N+1 attempts, omitted inherits
  the default. Answers `{ job_id, deduped }`.
- `relay.jobs.cancel { job_id?, key? }` — cancel a live job.
- `relay.jobs.list { status?, handler?, limit? }` — read-only drain
  inspection; status reads never mutate.
- `relay.schedules.create { name, handler, body?, cron, enabled? }`,
  `relay.schedules.update`, `relay.schedules.delete`,
  `relay.schedules.list` — cron timers with a per-schedule last/next
  fire readout. Cron is validated at write time on create **and**
  update: bad expressions fail the call, never fester.

`relay.webhooks.*` / `relay.subscriptions.*` are v2 (not built).

## Execution semantics

- **Claim-then-run.** Due rows are claimed (`SELECT … FOR UPDATE SKIP
  LOCKED`); a crash between claim and completion re-fires on the next
  sweep. At-least-once, always — never exactly-once.
- **Leases, not locks.** A `claimed` row whose `updated_at` is older
  than the 60s claim lease re-fires. A job running longer than the
  lease may dispatch twice concurrently — targets must be idempotent
  (caller contract, enforced by the key below).
- **Backoff that can't wedge.** Exponential from a 30s base, capped at
  1h. Failing jobs park in `backing_off` with `next_run_at` set — out
  of the drain path — so a permanently failing job never holds the
  queue non-empty.
- **Dispatch classification.** Transport failures, 429, and 5xx
  (incl. 502/503/504) retry with backoff. Other 4xx are handler
  errors and dead-letter at once, spending no budget: retrying refused
  bytes on a timer cannot change the verdict.
- **Idempotency keys.** Every invocation carries one in the body;
  targets dedup exactly as event handlers do. Re-enqueueing a live key
  is a no-op update (same id, body converged); re-enqueueing a
  terminal key returns the finished row and creates nothing — the
  machinery that kills self-retriggering loops, with attempt budgets
  as the backstop. Keys are single-use per retention window: repeat
  work needs fresh keys.
- **Long jobs.** Targets must complete or checkpoint within the 30s
  shim budget. Split long work into chained idempotent steps that read
  ticket state, not relay-passed cursors.
- **Ticket reporting, default-on with quiet flag.** Every linked job
  posts a one-line terminal-state comment with its job id unless
  enqueued with `quiet: true`; failure comments carry the next-retry
  time when there is one. Silence positively means not yet terminal.
  The write is best-effort: a failed comment is logged, never fails
  the job.

## Schedules

Five-field cron (`min hour dom month dow`, standard OR semantics for
dom/dow). File-declared entries (`RELAY_SCHEDULES`) converge by name:
`config`-origin rows are created, updated, and dropped when their line
disappears; API-created (`api`-origin) rows survive restarts untouched.
Each fire enqueues under `relay-sched:<name>:<minute>`, so a crash
between enqueue and bookkeeping re-fires into the same key instead of
duplicating. Disabled or future schedules never fire.

## Events (v1: engine table events only)

`RELAY_EVENT_RULES` maps table-event fields (e.g. `ticketsEvents`) to
handlers; redeliveries converge on a derived key, so at-least-once
delivery never duplicates work. The ephemeral bulk field is rejected:
custom event types are v2. Relay never interprets payloads — it moves
bytes on behalf of declared work; inbox content belongs to
ingestion-side product plugins.

## Configuration

`RELAY_DATABASE_URL` (required — relay's tables live beside it, search
pattern; missing registers `needs-configuration`, never a crash loop),
`RELAY_WORKERS` (default 4), `RELAY_POLL_INTERVAL` (default 15s;
documents granularity — event-driven accuracy is not promised),
`RELAY_RETENTION_DAYS` (default 30; live rows are never pruned),
`RELAY_MAX_ATTEMPTS` (default 5), all from the plugin's ini — the
environment never moves them. A passworded database role's password is
the `PGPASSWORD` secret (`relay-plugin.secrets`), never part of the
URL.

## Vocabulary proposal

`relay.dsl` (`RelayJobs` / `RelaySchedules`) is announced at
registration and recorded as a proposal; an operator approves it via
`/schema/apply` with `"relay"` as the fragment. Until then the server
reports `needs-schema` — its finding, not an error to fix in code.
`ticket_id` is a plain uuid with no FK on purpose: relay links to
tickets but must never constrain their lifecycle.

## Permissions manifest

What this plugin may touch is declared in
[`plugins/relay/permissions.txt`](../../../../plugins/relay/permissions.txt):
one `<action> <resource>` grant per line, announced at registration and recorded as `declared_permissions`, materialised when an operator approves the AccessRequests ticket the server files (see [Plugins](../../plugins.md) (Permissions)).

## See also

- [Plugins](../../plugins.md) — the plugin model, auth, and the request envelope.
- [Plugin-owned schema](../../plugin-schema.md) — fragments and the proposal flow.
- [Subscriptions & events](../../subscriptions-and-events.md) — table events and ephemeral pub/sub.
- [Tickets](../../tickets.md) — the human side of a durable process.
- [Configuration](../../configuration.md) — environment and ini configuration.

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/relay"}
filter: {"component": {"_in": ["plugins", "plugins/relay"]}}
```
