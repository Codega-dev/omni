# State–function binding

Bind computer (`kind=plugin`) workflow states to the function that does the
state's work — declaratively, visibly, per template — instead of hiding the
binding in plugin code that happens to watch for the state.

Status: **implemented** (Phases 1–3). Shipped: binding columns
(`handler`, `outcome_routes`, timeouts, attempts, sweep interval) with
mandatory-binding validation; anchor fan-out to kind channels; shared
library (`plugin/marks` durable claims, `OnBoundState` subscribe + sweep
+ outcome-constrained moves with TicketLog replay check); server
mutation idempotency keys (`X-Idempotency-Key`, user-scoped, 24h);
`mci bindings` findings command; seeded bindings for all shipped
computer states. Deferred items and the decision record (§§14–15) stand
as written. One test scar worth knowing: the stuck-path test once
flaked on coarse platform clocks (same-tick reads vs a 1ns timeout) —
`BoundRunner` now takes an injectable clock and the test drives a manual
one.

## 1. Goal

For a computer state, answer "what is the computer doing?" on the state
itself. Split responsibilities:

* **Function** = pure work. Takes ticket context, returns an outcome.
  Never owns routing.
* **State** = routing policy. Declares the expected handler and the outcome
  edges; moves happen along pre-existing transitions.

Non-goals: in-process hooks in omni (the server stays dumb); replacing
human transitions; a general workflow language; exactly-once anything.

## 2. Principles (load-bearing, do not relitigate per phase)

1. **Permissions are the gate.** Any plugin holding the grants may act on a
   ticket. There is no actor/service plugin taxonomy — a plugin that never
   writes simply isn't granted write (least privilege per deployment, not
   per category).
2. **Unenforceable, but observable.** Nothing stops a permitted plugin from
   subscribing or writing outside the bindings. Bindings declare intent;
   `TicketLog` actor stamps show reality. Expected-vs-actual is a review
   query, not a denial.
3. **At-least-once, always — never exactly-once.** Same stance as relay
   (`docs/kb/plugins/relay/relay.md: Execution semantics`,
   `plugins/relay/sweep.go: processJob`): claim-then-run, idempotency keys,
   "non-idempotent targets are caller error."
4. **Don't declare what nothing enforces.** No ordered multi-handler lists
   without an invoker, no guarantees without a mechanism behind them.
5. **The FSM is the concurrency control.** Moves are edge-based from current
   state; concurrent movers serialize (first wins, loser gets a clean
   denial + log row). No corruption is possible at the state level, so no
   single-writer enforcement is needed or wanted.

## 3. Core model

* **One binding per state**: the expected handler (a reverse-RPC name,
  e.g. `ci.run`) plus the expected outcome edges. Unlimited *reactors* may
  additionally subscribe (side-effect-only by convention, visible in audit).
* **No central driver, no mci dependency.** Every plugin subscribes to what
  it cares about and acts itself; common code lives in a shared library.
  (A central executor was considered and rejected: mci isn't always
  present, per-DSL executors duplicate leases/retries/audit, and an
  in-engine driver breaks the dumb-server invariant. Relay's dispatcher
  sets the precedent — it "moves bytes on behalf of declared work" and
  deliberately "never owns ticket semantics"
  (`plugins/relay/dispatch.go: dispatchJob`).)
* **Composition is plugin-to-plugin RPC.** Multi-step ordered work is one
  bound handler orchestrating via server-mediated calls (`PluginCaller` in
  `plugins/relay/dispatch.go`: no direct addresses, identity vouched per
  hop). Order, error handling, and compensation live in code where they're
  testable; single writer preserved.
* **No ordered multi-binding.** Order without an invoker is a false promise
  (both handlers wake on the same event); real order is pipeline semantics
  (handoff, completion, partial-failure compensation — saga territory);
  ordered lists also head-of-line-block and make routing nondeterministic
  (first-mover wins `Passed` vs `Failed`). If declarative fan-out is ever
  needed, it must be an explicitly *unordered, non-routing* notify set —
  never an ordered routing list.

## 4. Binding schema

On `WorkflowStates` (nullable; meaningful only when `kind=plugin`),
declared in the template's DSL fragment, operator-approved via
`/schema/apply` like any fragment:

| Column | Meaning |
|---|---|
| `handler` | Reverse-RPC name, e.g. `ci.run`. |
| `outcome_routes` | Outcome → state map, same template (`{passed: Passed, failed: Failed}`; extensible to `skipped`, `needs-info`, …). Shipped as a map from day one — no binary special case. |
| `rpc_timeout_secs` | Budget for one handler call. Default 30 (matches the SDK transport cap and relay's `shimTimeout`; relay's precedent of a *named per-handler override* applies — `plugins/relay/dispatch.go: shimTimeout`). Long work uses ack-and-work: reply fast with acceptance, completion observed via state exit. |
| `completion_timeout_secs` | Max residence before the ticket is deemed stuck → reclaim/retry, then park + alert. Per binding, not global: seconds for notify, tens of minutes for CI, up to an hour+ for deploys. |
| `max_attempts` | Whole-unit retries before parking. `1` for non-retryable work (deploys must park, never auto-retry). Worst-case residence ≈ `max_attempts × completion_timeout_secs`. |
| `sweep_interval_secs` | How often the bound plugin re-scans (default minutes; §9). |

Worked examples:

* `notify.slack`: rpc 10s, completion 5m, attempts 3 — fast, safe to retry.
* `ci.run`: rpc 30s (ack-and-work), completion 30m, attempts 2.
* `deploy.ship`: rpc 30s (ack-and-work), completion 1h, attempts 1, then park + page. Never auto-retry a deploy.

DSL authors declare the *interface* (`state awaiting_ci needs run()->ok/fail`);
operators bind the *implementation*. Default implementer is the DSL provider;
rebinding (e.g. swapping CI vendors) needs no ticket-type fork. Bind-time
validation: handler registered? serving identity matches the pinned one?
outcome edges exist as plugin-crossable edges? Handler identity readable on
the template's scope?

Binding is mandatory: a `kind=plugin` state without a handler is a
converge/apply-time error — a computer state with nothing to run is a
modeling bug, and an unbound computer state is a ticket trap (arrives,
nobody home). Migration: existing computer states (e.g. mci-converged
vocabularies) must have bindings seeded, or be rekinded, before this
validation lands.

Agreed defaults: `rpc_timeout_secs` 30 unless the binding says otherwise;
`sweep_interval_secs` 120; marks retention 30d.

## 5. Claim model and timeout relationships

* **Claim lease** (relay-style, ~60s against `updated_at`,
  `plugins/relay/jobs.go: claimLease`): crash-reclaim window for a single
  attempt. Expiry lets another instance reclaim the *same* attempt.
* **Completion timeout**: end-to-end residence for the whole unit. Expiry
  consumes one attempt (re-invoke) or parks (attempts exhausted).
* Lease ≪ completion timeout, always: the lease detects dead *workers*,
  the timeout detects dead *work*.
* Attempt accounting lives in the library marks table (§7); retries reuse
  the same attempt lineage, new entries (re-entry after exit) start new
  lineage — no clocks needed for correctness, only for lease expiry.

## 6. Execution semantics

* The bound handler acts **entirely as itself**: work + ticket moves under
  its own grants through the existing owner route (edge/actor/guard checks,
  `TicketLog` on allow and deny — extend with regression tests in the style
  of `TestRegression_HumanCannotFirePluginMove`).
* **The move is the marker.** Redelivered event → refetch → ticket already
  left my state → no-op. No separate bookkeeping for routing handlers.
* **Outcome-enum discipline for v1**: the handler's routing power is the
  declared edges. (No freeform "plugins say what to write"; a future
  allowlisted field map, validated server-side, is the only acceptable
  extension.)
* Ground truth is **observed ticket state**, not the RPC reply: the reply
  completes the invocation record; routing authority stays with what the
  ticket shows. Short handlers converge immediately; long ones converge on
  exit. Disagreement fires an alert.

## 7. Library mark system (durable dedup)

`Dedup.Seen` (`plugin/dedup.go`) is in-memory, per-process, time-coarse, and
lost on restart — fine as an L1, insufficient as the system. The library
provides durable claim-then-run backed by a **library-owned shared table**
(relay-precedent self-migration, e.g. `plugins/relay/store_pg.go: migrate`;
no core schema change):

* **Key = (plugin, ticket, state, generation)**, no clocks for correctness:
  no open claim + ticket in my state → new work; open claim → duplicate;
  re-entry after completion → fresh claim (generation advances on observed
  exit + re-entry).
* **Unique constraint serializes concurrent claims across instances** —
  the one thing memory dedup cannot do.
* `plugin_id` column isolates plugins (no cross-marking — cheap
  rogue-mitigation). TTL + sweep retention (~30d), window documented.
* **Fail closed**: marks store unreachable → don't act. Missed work
  surfaces via stuck-ticket alerting; duplicate side effects are worse.
* **The mark key doubles as the idempotency key handed to external
  systems** (charge, deploy, notify) — one key from event to external
  effect, closing the crash-after-effect window as far as it can be closed.
* Default-on inside `OnBoundState` (opt-out for pure readers); same call
  shape as `Seen` for migration. Crash-after-external-effect-before-complete
  remains irreducible — only effect-side keys cover it; say so in the docs.

Server-side **mutation idempotency keys** on the ticket-write path are the
complementary mechanical improvement: server keeps `(key → result)`, replays
return the prior result. Kills duplicate ticket writes with zero per-function
thought; shrinks the problem to external effects, where it fundamentally lives.

## 8. Subscriptions: what filters can and cannot do

`EventFilter` matches event-level metadata only (eventType, resourceType,
resourceID, groupID, actorUserID — AND of lists;
`eventFilter.matches` in `schema.go`). Table-mutation events carry **no
payload** (`Payload` nil by design; `internal/eventbus/event.go`), so
"notify me only on A→B" is inexpressible. The pattern is:

```graphql
subscription { ticketsEvents(filter: { eventType: ["tickets.updated"], groupId: [...] }) }
```

…then refetch and compare `stateId`, no-op otherwise. The
refetch-and-compare is load-bearing regardless (state can change between
delivery and read). One indexed PK read per wakeup is cheap; do not build
payload-path filtering to save it.

## 9. Reconciliation sweep (downtime catch-up + stuck detection)

Events for speed, sweep for completeness. Relay sets the template and the
honesty bar: documented poll granularity, "event-driven accuracy is not
promised" (`plugins/relay/sweep.go: run`, `sweepOnce` — one pass per tick,
worker-bounded batch, mid-sweep dues wait).

* **Order: subscribe → initial sweep → steady sweeps.** Overlap collapses
  on claims; sweep-then-subscribe would lose tickets.
* **One loop, two duties**: *catch-up* (in my states, no open claim →
  claim + handle: covers downtime, partitions, dropped connections) and
  *stuck* (open claims past lease/timeout → reclaim/retry/park + alert:
  covers my own crash mid-work). Steady ticks query unclaimed-or-overdue
  only.
* Bounded oldest-first batches per tick drain backlogs progressively (no
  thundering herd after long outages). Jitter intervals across instances
  (±25% on the 120s default).
* **What a sweep offers, in what order.** Each tick lists at most
  `SweepLimit` tickets resting in the bound state, oldest `updated_at`
  first, and offers them in that order. For each row the sweep takes a
  worker slot and runs the claim half itself: refetch, the residence
  check (reset lineage of a ticket that left; fail an own open claim past
  `CompletionTimeout`), then `Claim`. Only a won claim keeps its slot and
  goes to a worker. A row the store refuses — parked after spent
  attempts, deferred until later, backing off after a failure, or freshly
  claimed elsewhere — gives its slot back at once and the sweep goes on
  to the next row, so it costs no worker and adds no store call. With
  `Concurrency` n one tick starts up to n workable tickets however many
  unworkable ones precede them; the tick stops when the pool is full or
  the listed rows run out. (Plan 495: before this, a parked oldest ticket
  that nothing ever updates took the only worker every tick and starved
  the rest of the state.) Events dropped on a full pool are left to this
  sweep.
* **Sweep feeds the same handler entry point as events** — claim →
  refetch-verify → act. No second implementation.
* Library shape: `OnBoundState(..., WithSweep(every))` riding the plugin
  `Run` lifecycle. Residual, documented: detection latency floor = sweep
  interval; a ticket entering *and exiting* between sweeps with its event
  lost is invisible (correctly — the mover owns the consequence, audit
  shows it, unexpected-exit alerts cover the rest).

## 10. Security walk-through (per hop)

1. **Observe**: metadata-only events; driver holds no special read (there
   is no driver — each plugin reads what its grants allow).
2. **Invoke scope**: pass IDs only, never field contents. The handler
   refetches under its own group-scoped grants — a handler that shouldn't
   see the ticket gets nothing back and no-ops. Scoping enforces itself;
   an explicit readability precheck is optional optimization.
3. **Pinned identity**: bind `handler name → plugin identity`; verify the
   currently-serving identity at call time (`ModeExclusive` already rejects
   a *different* registrant; same-identity replacement is legitimate
   restart). Stranger serving a bound name → refuse + park + alert.
4. **Handler authenticates its caller (MUST)**: `POST /plugin/<name>` is
   reachable by any authenticated principal; the server-vouched envelope
   (`Identity` + `Quota` in the `rpc.request` frame; context, never body)
   must show the expected caller or the handler refuses. Without this,
   anyone with a key triggers side effects directly. SDK helper + lint.
5. **Least-privilege grants**: handler identities hold read + exactly the
   edges they must cross; service-style handlers hold no ticket write at
   all. Blast radius of a rogue handler = its existing grants; the binding
   grants no new power, only homework. Revocation = kill binding or key.
6. **Attribution**: actor stamps on every move; `TicketLog` detail records
   handler, serving identity, attempt, outcome. Post-incident, which
   handler caused which move is answerable.
7. **Break-glass**: every bound state SHOULD carry a human
   cancel/intervene edge (template lint rule) — if the handler dies, no
   mechanism moves the ticket; someone needs a lawful path out.

Residuals, plainly: plugin compromise = its grants' worth of damage
(contained by narrow grants, revocation, audit); host compromise = game
over (keys live in process memory; same-identity takeover is logged as
`registrant replaced` — detection, not prevention); break-glass is a
bypass by design (gate it, alert it).

## 11. Outside-the-system action; multi-binding; idempotency residue

* Bypass is unenforceable by design and observable by construction. Add one
  cheap signal: a periodic **"unbound writers" finding** (movers through
  states they aren't bound to, from audit vs. bindings) for review.
* **No multi-binding.** (See §3: false promises, saga semantics, HOL
  blocking, nondeterministic routing.)
* Idempotency burden, narrowed: readers need nothing; routers get it free
  (move = marker); reactors need marks (library, §7); crash windows need
  effect-side keys (irreducible — §7).

## 12. Template rules: one lock, rest lints

* `kind=plugin` without a handler: **hard error** at converge/apply (the
  one lock; §4). Everything below is a lint, not a lock.
* Bound state SHOULD have a human cancel/intervene edge.
* Bound state's plugin edges SHOULD equal the declared outcome set.
* **No auto-fire exits from bound states** (lint; §16 — they race the
  handler and can't rescue stuck tickets anyway).
* "State X bound to H, H not registered" is a board-visible finding (data
  already on `Plugins` rows).
* "Unbound writers" periodic finding (§11).

## 13. Observability

In-flight rendering ("running `ci.run` · attempt 2 · 40s", last-error
tooltip), operator Retry / Skip-to-state (permission-gated), parked +
dead-letter + unexpected-exit + registration-absence alerts. Every move
stamped; expected-vs-actual actor a review query.

## 14. Rollout

* **Phase 1 — metadata only.** Binding columns + designer display + this
  doc. No enforcement. Value: visibility, zero risk.
* **Phase 2 — library.** `OnBoundState` (subscribe, claim, sweep,
  outcome-constrained `MoveTo`), durable marks table, default-on.
  Migrate remaining bespoke watchers onto it.
* **Phase 3 — server assists.** Mutation idempotency keys; template lints;
  registration-presence + unbound-writer findings.
* **Deferred, only on evidence**: unordered non-routing notify sets;
  read-only central watchdog (observes, never writes) if per-actor sweeps
  prove inadequate.

## 16. Edges and gates: scenario notes

Setup for the examples: `InWork --(human "Run CI")--> AwaitingCI [bound:
`ci.run`, outcomes `{passed: Passed, failed: Failed}`, completion 30m,
attempts 2] --(plugin "CI passed"/"CI failed")--> Passed/Failed`, plus a
human `Cancel CI` edge back to `InWork`, and a guard on the passing edge
requiring `ci_report_url` set.

* **Entry path is irrelevant.** Human edge, plugin edge, auto-fire entry,
  create/bulk/direct — entry is entry; the binding fires on observed
  entry (§9 covers the gaps).
* **Exit guards are evaluated normally** by the owner route at crossing
  time. The handler sets preconditions first (field writes under its own
  grants), then moves. Guard denial → denial row, no state change, claim
  retained, no attempt consumed; the field-set write itself wakes the
  handler for a self-healing retry.
* **No auto-fire exits from bound states.** They race the handler, and a
  resting ticket generates no re-evaluation — so they cannot rescue stuck
  tickets anyway; that's the bound plugin's sweep via `completion_timeout_secs`.
* **Human cancel mid-work is safe by construction**: the late handler move
  is denied ("no transition from current state"); the handler logs
  superseded and completes.
* **Re-entry is new work**: exit + re-entry advances the claim generation
  → fresh claim, full re-execution.
* **Rebind mid-flight degrades safe**: the old handler's moves are still
  grant-gated (audit shows unbound-writer if they land); a new handler
  defers to any open claim for (ticket, state) regardless of plugin;
  removed edges deny cleanly into human hands.

## 15. Decisions recorded

1. **Decided: every entry, mandatory binding.** `kind=plugin` requires a
   handler (converge-time error), and the binding conceptually covers every
   entry path — human edge, plugin edge, auto-fire entry, create/bulk/direct
   writes. Coverage mechanism: complete observation (typed path + fanned
   anchor publishes, Q6) plus sweep catch-up (§9).
2. **Decided: outcome map immediately.** `outcome_routes`, no binary
   special case.
3. **Restated (was driver-era): two scopes, no conflict.** Ticket-routing
   authority is observed ticket state (§6). Between plugins, an RPC reply
   IS authoritative — the caller has nothing else to observe, since the
   callee writes nothing. Corollary: RPC timeout means *unknown*, never
   *failure* — retry idempotently with the same key or reconcile; assume
   nothing.
4. **Decided: sweep default 120s (±25% jitter); marks retention 30d.**
5. **Decided: library self-migration, relay-style.** No core schema change.
6. **Decided: fan anchor publishes out to kind channels.** A direct
   `updateTickets` on a typed row emits the kind event (e.g.
   `bugs.updated`) as well as `tickets.updated`. The typed-mutation path
   must not double-publish. Subscribers on both channels may see both —
   dedup via the state check as usual.
