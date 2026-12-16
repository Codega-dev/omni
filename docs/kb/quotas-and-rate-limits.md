# Quotas & rate limits

omni applies two unrelated kinds of throttle, and it is worth keeping them apart
from the start:

- **Quotas** are *billing/plan* limits — how much B2 storage a user may consume,
  how much they may spend on AI in a month. They are slow-moving, tied to a plan,
  and enforced by whoever does the spending (a plugin), not by the request path.
- **Rate limits** are *request rate* limits — how much query time a user may burn
  per second. They are fast-moving, per-request, and enforced by middleware in
  front of `/query`; their numbers come from the same `Plans`.

A user can be comfortably inside their storage quota and still get rate-limited
for hammering the API, or sit idle and still be over their plan's storage cap.
They answer different questions. This page covers both, quotas first.

True to *the server stays dumb*, omni does not decide what a quota *means* or what
to do when one is exceeded — it measures usage, vouches for the numbers, and hands
them to the code that spends (a plugin). The plan-enforcement policy lives with the
spender.

---

## Quotas (billing / plan limits)

### The model

A request carries **two** quotas — one per billing axis — each a
`pluginproto.Quota` (`internal/pluginproto/pluginproto.go`). An action
gated on spending is allowed only while **neither** axis is over (deny
if user-over OR group-over; see `pluginproto.Allow`):

```go
type Quota struct {
    MaxStorageBytes   int64 // plan limit for B2 storage, bytes; <0 = unlimited, 0 = deny-all
    StorageBytesUsed  int64 // current usage: sum of this axis' StorageDelta rows, clamped at 0
    MaxAISpendCents   int64 // monthly LLM spend cap, USD cents; <0 = unlimited, 0 = deny-all (100 = $1.00)
    AISpendCentsMonth int64 // spend charged so far this calendar month (UTC), USD cents
}
```

Two limits ship today — **B2 storage** and **AI spend** — each paired with a
current-usage figure so the spender can compare the two without a second lookup.
The same shape measures both axes:

| | **User quota** | **Group quota** |
|---|---|---|
| Limits from | the caller's plan (`users → plans`) | the billing group's plan (`groups → plans`) |
| Usage from | `StorageDelta` / `AiCalls` rows with this `user_id` | rows with this `group_id` |
| Missing | no plan / unknown user / query error → `-1`/`-1` unlimited sentinel | no billing group or no group plan / error → `-1`/`-1` unlimited sentinel |

**A negative limit means unlimited; zero means deny-all — even at zero
usage.** This is a documented invariant on the type. A `MaxStorageBytes`
of `-1` is *no cap*; a `MaxStorageBytes` of `0` denies every write,
including the first byte. The zero-value `Quota{}` as a whole therefore
means "deny on every axis," and the server never sends it as a
measurement: no-plan and error paths return the explicit
`UnlimitedQuota()` sentinel (`MaxStorageBytes: -1`,
`MaxAISpendCents: -1`), never the zero value — so fail-open is always
deliberate and visible. A handler that gets `ok == false` (no envelope
at all, e.g. an older server) likewise treats the axis as unlimited.

> **Migration note (Plan 179):** limits used to be `0 = unlimited`.
> Every `0` limit in existing `Plans` rows is converged to `-1` by the
> `migrateQuotaSentinel` boot fixup (`cmd/omni/migratequotasentinel.go`;
> idempotent, runs before self-migrate), and the DSL defaults are now
> `default(-1)`. If you read this page from an older checkout, invert
> the `0` rule above.

### Where the limits and usage live

Quota data is ordinary schema data — tables and billing links in `schema/core-auth.dsl`,
no special engine support:

| Table | Holds |
|---|---|
| `Plans` | `max_storage_bytes`, `max_ai_spend_cents_month` (both `default(-1)` = unlimited); `query_budget_ms`, `query_refill_ms_per_sec` (nullable rate-limit values, see [Rate limits](#rate-limits-request-rate)) |
| `Users.plan_id` | FK to `Plans`; `null` = no plan = unlimited |
| `Groups.plan_id` | FK to `Plans`; `null` = inherit = unlimited |
| `Users.billing_group_id` | FK to `Groups`; the group whose quota gates this user (`null` = derive: the single direct membership, else unlimited) |
| `StorageDelta` | one row per storage change: `user_id`, `group_id` (nullable), `bytes_delta` (+ upload / − delete) |
| `AiCalls` | one row per LLM call: `user_id`, `group_id` (nullable), `amount_cents`, `recorded_at` |
| `QueryUsage` | one row per user, billing group and minute: `user_id`, `group_id` (nullable), `minute`, `requests`, `query_ms`, `plugin_wait_ms` (see [The query-time ledger](#the-query-time-ledger)) |

The plan limits are static (a `Plans` row); usage is *accumulated* from append-only
delta rows. The billing root is `Groups.plan_id` plus `Users.billing_group_id`:
an explicit `billing_group_id` always wins; without one, the caller's single
direct membership is the billing group; with zero or many memberships (including
plugin callers, who see every group) there is no billing group
and the group axis is unlimited. The server never sums over all visible groups —
a multi-group caller sets an explicit `billing_group_id`.

Usage rows carry **both** IDs, stamped at write time — the authoring user and
the server-vouched billing group from the request envelope
(`Identity.BillingGroupID`) — and group sums filter on `group_id`, never
derived at read time (membership moves). Rows with a `NULL` `group_id`
(pre-backfill history, or writes from callers with no billing group) count
toward the user's sums and are excluded from every group's sums.

### How usage is accounted (StorageDelta)

There is no running `storage_bytes_used` counter to keep correct. Instead, every
event that changes a user's storage footprint writes a `StorageDelta` row —
`bytes_delta` positive for an upload, negative for a delete (per the column's own
doc string). Current usage is the **sum** of those rows:

```sql
SELECT GREATEST(COALESCE(SUM(bytes_delta), 0), 0) FROM storagedelta WHERE user_id = $1
```

(The `GREATEST` clamps deletes that overshoot back to zero — usage never
reads back negative.) Append-only deltas mean usage is always reconstructible
and never drifts out of sync with a counter that a failed write forgot to
bump. AI spend works the same way — `AiCalls` rows summed for the current
calendar month (UTC):

```sql
SELECT COALESCE(SUM(amount_cents), 0)
FROM   aicalls
WHERE  user_id = $1
  AND  to_char(recorded_at AT TIME ZONE 'UTC', 'YYYY-MM') = $2
```

Group usage sums the same rows filtered on the other axis
(`WHERE group_id = $1`), which is why writers must stamp `group_id` at
write time. Storage is cumulative across all history; AI spend resets
with the calendar month (UTC) — last month's rows never leak into this
month's sums.

### How the quota is enriched

When a client calls a plugin, the server resolves both quotas and attaches
them to the request envelope. The resolution is `enrichQuota` in `cmd/omni/main.go`:

1. Look up the user's plan (`users → plans` on `plan_id`) and copy
   `max_storage_bytes` / `max_ai_spend_cents_month` into the user quota.
2. Sum `StorageDelta` for the user into `StorageBytesUsed` (clamped at 0).
3. Sum this month's `AiCalls` into `AISpendCentsMonth`.
4. Resolve the billing group (`Users.billing_group_id`, else the single
   direct membership, else none) and repeat steps 1–3 on the group axis:
   join `groups → plans`, sum `StorageDelta WHERE group_id`, sum this
   month's `AiCalls WHERE group_id`.

No plan row, an unknown user/group, or any query error leaves that axis
at the explicit `UnlimitedQuota()` sentinel (`-1`/`-1`) — fail-open, by
construction. `enrichQuota` is wired onto the plugin HTTP shim as
`pluginShim.EnrichQuota` (`cmd/omni/main.go`), the hook
`internal/engine/plugin_http.go` calls when proxying a request to a
plugin. The hook only runs when the request carries an authenticated
user (`identity.UserID != ""`); the resolver's quotas are forwarded
even when it reports an error, never turned into a failed call.

### How it reaches a plugin

Both quotas travel inside the reverse-RPC request envelope alongside the
caller's `Identity` (see [Plugins](plugins.md)). On the plugin side the SDK lifts
them off the envelope and onto the handler's context, so plugin code reads them the same
way it reads identity:

```go
func (s *server) generate(ctx context.Context, body []byte) ([]byte, error) {
    // Missing envelope (ok == false) → unlimited; negative → unlimited;
    // zero → deny even at zero usage. Deny if EITHER axis is over.
    if uq, ok := plugin.QuotaFromContext(ctx); ok && uq.AIOver() {
        return nil, fmt.Errorf("monthly AI budget exhausted")
    }
    if gq, ok := plugin.GroupQuotaFromContext(ctx); ok && gq.AIOver() {
        return nil, fmt.Errorf("group monthly AI budget exhausted")
    }
    // ... make the LLM call, then record an AiCalls row with BOTH ids ...
}
```

Under the hood this is `pluginproto.WithQuota` / `pluginproto.WithGroupQuota`
and the matching `...FromContext` helpers; the SDK aliases them as
`plugin.Quota` / `plugin.GroupQuotaFromContext` (`plugin/plugin.go`).
`pluginproto.Allow(user, group)` is the same AND rule as a helper. A handler
that gets `ok == false` received no quota envelope for that axis and must treat it
as unlimited.

### Where it is enforced

Quotas are **not** enforced by the engine. omni measures and vouches; it does not
block. The check belongs to whoever does the spending:

- An **AI plugin** compares `AISpendCentsMonth` against `MaxAISpendCents` on
  **both** axes before calling the model, and writes an `AiCalls` row stamped
  with `user_id` **and** `group_id` (the envelope's
  `Identity.BillingGroupID`; empty stamps `NULL`) after — so the next request's
  `enrichQuota` sees the new spend on both axes.
- Anything that **uploads on a user's behalf** compares `StorageBytesUsed` against
  `MaxStorageBytes` on both axes and writes a `StorageDelta` row stamped the same way.

This is *the server stays dumb* applied to billing: the engine has no concept of "a
plan," "a budget," or "over quota." It joins some tables, sums some rows, and reports
the totals. The decision — allow, deny, warn, upgrade — is a product decision, and
product decisions live outside the server, in the plugin or the consumer.

---

## Rate limits (request rate)

A wholly separate mechanism, sitting in front of `/query` (and `/plugin/` and
`/files/`), bounds how fast any one user can drive the API. It is request-rate
control, not billing, and it is enforced by the server directly because it protects
the server itself. Its *numbers*, though, are configuration in the database: they
come from `Plans`, per user and per billing group, and change without a restart.

### What it limits, and per what key

The limiter (`internal/ratelimit/`) charges a budget **measured in milliseconds of
query time** — not a request count. A request draws on up to two token buckets
(**axes**):

- the **user axis**, keyed by user id, with limits from the user's plan
  (`Users.plan_id`);
- the **group axis**, keyed `group:<id>` and shared by every member, with limits
  from the plan of the user's billing group (`Groups.plan_id`).

Each bucket has two limits:

- **Capacity** (`Plans.query_budget_ms`) — the burst budget, in ms. A request is
  admitted while the bucket has any positive balance.
- **Refill rate** (`Plans.query_refill_ms_per_sec`) — ms of budget credited per
  second of wall-clock time.
- After a request runs, its *measured duration* is **charged back** to every axis
  it drew on, minus any wait reported via `ratelimit.Exclude`.

Charging actual duration is the key idea: a slow, expensive query throttles a user
*more* than a cheap one. The bucket may go **negative** when a query costs more than
the remaining balance — the caller then waits out the deficit.

A relayed call (`/plugin/<handler>`, a plugin tool on `/mcp`) is charged its
duration minus the wait on the plugin (`PluginHTTPHandler.Call` reports it via
`ratelimit.Exclude`): time the server only waited for the plugin's reply is not
the server's work, the model cost behind it rides the AI-spend quota instead,
and what the plugin does on this server as the caller (`plugin.AsCaller`) is
charged by those requests themselves — so counting it again in the outer call
would charge twice.

### Where the limits come from

Both columns are nullable on `Plans`: **null = server default, negative capacity =
unlimited**. Resolution (`resolveRateLimits` in `cmd/omni/ratelimits.go`) reuses the
quota rules:

| Axis | Limits | Missing |
|---|---|---|
| User | the user's plan; each null column falls back to the server default | no plan → server default |
| Group | the plan of the billing group `resolveBillingGroupID` names (explicit `Users.billing_group_id`, else the single direct membership) | no billing group, or a group with no plan → **no group axis** |

A request is admitted only while **both** axes have budget, and its duration is
charged to both — the same "deny if either is over" rule as quotas. Super-admin and
plugin callers have no group axis unless they set an explicit `billing_group_id`.

An unknown user or a failing lookup falls back to the **server default** for the
user axis with no group axis, and the error is logged: it fails open to the default,
never to unlimited and never to deny-all.

**Server defaults** (`defaultQueryBudgetMS`, `defaultQueryRefillMSPerSec` in
`cmd/omni/ratelimits.go`): **60,000 ms capacity, 20,000 ms/s refill**. They are only
the fallback; `Plans` are the knob.

### Cache and the no-restart guarantee

Each user's resolved limits and billing group are cached in memory for
**30 seconds** (`rateLimitCacheTTL`), so a request on a cache hit makes no database
round trip. A change to `Plans`, `Users.plan_id`, `Users.billing_group_id` or
`Groups.plan_id` therefore takes effect within 30 seconds, with no restart; there is
no row-change hook. A fallback caused by a query error is remembered for only 5
seconds. An existing bucket adopts new limits on its next refill; if its capacity
dropped, its balance is clamped to the new capacity. Cache entries are evicted on
the same 5-minute sweep as idle buckets.

### Admission and the gate

The flow per request (`internal/ratelimit/middleware.go`, `cmd/omni/ratelimits.go`):

1. Extract the user id (`userIDFromRequest`). **An empty id — an unauthenticated
   request — is not limited.**
2. Resolve the axes (cached). A negative capacity admits unconditionally and is
   never charged.
3. `AllowLimits` refills each bucket for elapsed time, then admits iff every balance
   is positive. The pre-query gate needs only a positive balance, because a query's
   true cost is unknown until it has run.
4. Over budget → **HTTP 429** `rate limit exceeded` with `Retry-After` computed from
   the real deficit: seconds until the balance is positive again at the refill rate,
   rounded up, at least 1 (the deepest deficit across axes). A client that obeys it
   retries when the bucket really has room. (For a plugin, the 429 surfaces as a
   `*plugin.TransportError` — back off and retry.)
5. Otherwise run the request under a hard **30-second timeout** (`queryTimeout`;
   `/plugin/` has none, its handler bounds itself), then charge the measured
   duration minus the excluded wait (`ratelimit.Exclude`, the relayed plugin
   wait) to every axis, never less than zero.

**WebSocket subscriptions bypass the limiter entirely** (`rateLimit` in
`cmd/omni/middleware.go`): charging a long-lived connection's whole duration is
meaningless, and the 30s timeout would close the socket.

### Giving a service account its own budget

One identity can carry a lot of work — a service account that drives every plan run,
chat turn and filing call burns the default budget fast. Nothing is hard-coded per
account: create a Plan with the wanted values and point the account's `Users.plan_id`
at it. Negative `query_budget_ms` means unlimited; null leaves a column at the server
default.

```sql
-- a plan with a 60s burst refilling 20s of query time per second ...
INSERT INTO plans (name, query_budget_ms, query_refill_ms_per_sec)
VALUES ('service-account', 60000, 20000);
-- ... or no query-time limit at all
INSERT INTO plans (name, query_budget_ms) VALUES ('service-unlimited', -1);

UPDATE users
   SET plan_id = (SELECT id FROM plans WHERE name = 'service-account')
 WHERE email = 'svc@example.com';
```

It takes effect within the 30-second cache TTL. The plan also carries the storage
and AI-spend quotas (both default `-1`, unlimited); set `max_storage_bytes` and
`max_ai_spend_cents_month` on it if the account should be capped there.

### Eviction

Buckets are held in an in-memory `sync.Map`, one per key — matching omni's
single-instance deployment model. A background sweep
(`planRateLimiter.RunEviction`, started in `cmd/omni/main.go` with a 5-minute tick)
drops any bucket untouched for longer than `IdleEvict` (**10 minutes**) and any
expired cache entry, so memory doesn't grow without bound. Eviction only forgets
idle state; an active user's deficit is never wiped early.

### The query-time ledger

Rate-limit buckets are volatile; billing is not. The query-time ledger
(`QueryUsage` in `schema/core-auth.dsl`, written by `usageLedger` in
`cmd/omni/queryusage.go`) records what each user was actually charged, so the
owner can bill query time.

One row holds one finished minute for one user and billing group: `user_id`,
`group_id` (the billing group at write time; null = no group), `minute` (the
start, UTC, of the minute the requests finished in), `requests` (how many
requests the row counts), `query_ms` (server time charged to the query-time
budget, milliseconds) and `plugin_wait_ms` (time relayed calls waited on a
plugin; recorded, not charged, milliseconds).

Rows for one minute are summed, in both directions: the ledger adds each
request's charged and plugin-wait durations into an in-memory sum keyed by
(user, group, UTC minute), and readers sum rows — several rows may share a
user, group and minute (a restart, or a retry after a failed write).

Rows are written after the minute ends: the server flushes every 15 seconds
(`ledger.Run`), and each flush inserts one `queryusage` row per sum whose
minute is before the current minute. A failed insert keeps its sum for the
next flush; a sum older than one hour that still cannot be written is dropped
and counted in the log. A stop loses at most the minute in progress and one
tick — the server has no graceful shutdown.

Callers with unlimited limits are recorded too: `Limiter.OnCharged` fires for
every admitted request with at least one axis, whether or not its buckets were
charged. WebSocket subscriptions and unauthenticated requests are not recorded:
subscriptions bypass the limiter entirely, and a request with no user id has no
axis and never reaches the ledger.

One user's billable query time for a month (UTC), summed over whatever rows
its minutes accumulated:

```sql
SELECT COALESCE(SUM(query_ms), 0)
FROM   queryusage
WHERE  user_id = $1
  AND  to_char(minute AT TIME ZONE 'UTC', 'YYYY-MM') = $2
```

### Invariants worth knowing

- A key has **at most one bucket**, and a bucket's balance **never exceeds its
  capacity** (refill clamps to the ceiling).
- The limiter is **in-memory and per-process**. Restarting the server resets every
  bucket to full. There is no cross-instance coordination — by design, since omni
  runs as a single instance.

### The sign-in limit (unauthenticated routes)

The per-user limiter skips requests with no user id, so the unauthenticated email
sign-in routes (`POST /auth/email/start` and `/complete`) get their own limiter
(`authIPRateLimit` in `cmd/omni/authratelimit.go`). It reuses the same buckets with
two differences:

- **Keyed by client network**, not user: the IPv4 address, or the IPv6 /64.
  omni terminates TLS itself, so the connection address is the real client.
- **Counted in requests**, not milliseconds: `Limiter.Take` admits and debits one
  unit atomically, so a concurrent burst cannot slip past the check. The budget is
  10 requests back to back, refilling at 10 a minute; over budget answers **429**
  with `Retry-After`, before the body is read or the auth plugin is called.

It complements the auth plugin's per-address budget, which bounds guessing against
one inbox; see [the auth plugin](plugins/auth/auth.md).

---

## Reply size

Reply size is bounded by a fixed server guard set by `QUERY_REPLY_LIMIT`
(default 8 MiB), not by a plan quota. A `/query` reply over the limit is refused
with `REPLY_TOO_LARGE` (see [Queries & filtering](queries-and-filtering.md#pagination)).
The rate limit charges milliseconds of query time, not bytes,
so it does not bound reply size.

---

## Quotas vs rate limits, side by side

| | **Quota** | **Rate limit** |
|---|---|---|
| Question | "Is this user within their *plan*?" | "Is this user driving the API too *fast*?" |
| Unit | bytes stored, cents spent | milliseconds of query time |
| Configured by | `Plans` columns per user / billing group | `Plans.query_budget_ms` / `query_refill_ms_per_sec` per user / billing group (null = server default 60,000 / 20,000, negative = unlimited); read-through cache, 30s TTL |
| Timescale | per month / cumulative | per second |
| State | `Plans` + `Users`/`Groups` billing links + summed `StorageDelta` / `AiCalls` rows, per axis (durable) | in-memory token bucket per user and per group (volatile) |
| Enforced by | the spender (a plugin) | `ratelimit` middleware in front of `/query`, `/files/`, `/plugin/` |
| Over-limit signal | whatever the plugin decides | HTTP 429 with a deficit-based `Retry-After` |
| Server's role | measure & vouch; never block | block at the door |

## See also

- [Plugins](plugins.md) — the request envelope that carries the quota, and how a
  plugin reads it from context.
- [Files & storage](files-and-storage.md) — what `StorageDelta` is accounting for.
- [Auth & identity](auth-and-identity.md) — how the user id the limiter keys on is
  established.
