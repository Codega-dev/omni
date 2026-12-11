# Aggregates, series & dwell

omni generates three reporting surfaces from the schema: **aggregates** (count, sum,
avg, min, max — with optional grouping) for every table, **time-series**
(time-bucketed rollups with ltree-depth grouping and gap filling) for every table
declared as a `series`, and **dwell** (time-in-value per value, plus value→value
flows) for every table with a discrete column. All three are built from the schema
by the engine — there are no hand-written reporting resolvers.

Aggregates come from `buildAggregates` / `aggregateField` / `groupedByField` in
`internal/engine/aggregates.go` and `schema.go`. Series come from `series.go` and
`pgxsource_series.go`. Dwell comes from `dwell.go` and `pgxsource_dwell.go`.

## Aggregates

### What's generated

For every table `T`, the query root gains two fields:

| Field | Args | Returns |
|-------|------|---------|
| `<plural>Aggregate` | `filter: <T>Filter` | `<T>Aggregate!` |
| `<plural>GroupedBy` | `by: [<T>GroupByField!]!`, `filter`, `limit` | `[<T>GroupedBy!]!` |

The `filter` argument is the **same** `<T>Filter` the list query uses (see
[Queries & filtering](queries-and-filtering.md)) — so an aggregate over a filtered
subset uses exactly the predicate your list does.

### The aggregate envelope

`<T>Aggregate` is a Hasura-style envelope: `{ aggregate { count, sum, avg, min,
max } }`. Which columns appear under each sub-block depends on column type
(`buildAggregates`):

- **`count`** — always present, `Int!`, the row count.
- **`sum` / `avg`** — one field per **numeric** column (`int`, `decimal`),
  coerced to `Float` so the type is uniform regardless of int-vs-decimal.
- **`min` / `max`** — one field per **orderable** column: `int`, `decimal`,
  `date`, `time`, `timestamptz`, `text`. **`uuid` is excluded** — Postgres has no
  `min(uuid)` / `max(uuid)`, so the generator omits it (otherwise every table with
  an `id` column would break).

### Example schema

These examples use `AiCalls` from `schema/schema.dsl`:

```
table AiCalls {
  id           uuid         pk  default(gen_random_uuid())
  user_id      uuid             ->Users.id   filter
  amount_cents int                            "LLM call cost in USD cents (100 = $1.00)"
  recorded_at  timestamptz      default(now()) sort
}
```

`amount_cents` is the one numeric column, so it drives `sum`/`avg`/`min`/`max`;
`recorded_at` (timestamptz) adds `min`/`max`; `user_id` and `id` (uuid) appear
nowhere in the aggregate blocks.

### A simple aggregate

Total and average spend across a date window:

```graphql
query {
  aiCallsAggregate(
    filter: { recordedAt: { _gte: "2026-06-01T00:00:00Z", _lt: "2026-07-01T00:00:00Z" } }
  ) {
    aggregate {
      count
      sum { amountCents }
      avg { amountCents }
      max { amountCents recordedAt }
    }
  }
}
```

```json
{
  "data": {
    "aiCallsAggregate": {
      "aggregate": {
        "count": 1432,
        "sum": { "amountCents": 184300 },
        "avg": { "amountCents": 128.7 },
        "max": { "amountCents": 4200, "recordedAt": "2026-06-29T22:14:00Z" }
      }
    }
  }
}
```

This is also how you get a **total row count** to pair with a paginated list —
there's no count on the list query itself: run `<plural>Aggregate { aggregate {
count } }` with the same `filter`.

### curl

```sh
curl -s https://omni.example.com/query \
  -H "Authorization: Bearer $OMNI_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"query":"query { aiCallsAggregate { aggregate { count sum { amountCents } } } }"}'
```

```json
{"data":{"aiCallsAggregate":{"aggregate":{"count":1432,"sum":{"amountCents":184300}}}}}
```

### Grouped aggregates

`<plural>GroupedBy` rolls up by one or more columns. `by` is a required list of the
`<T>GroupByField` enum (one member per column, name uppercased); each result row
carries a `key` object with the grouped column values plus the same `aggregate`
block. `limit` caps the number of groups.

Spend per user:

```graphql
query {
  aiCallsGroupedBy(by: [USER_ID], limit: 100) {
    key { userId }
    aggregate {
      count
      sum { amountCents }
    }
  }
}
```

```json
{
  "data": {
    "aiCallsGroupedBy": [
      { "key": { "userId": "8b1d…" }, "aggregate": { "count": 920, "sum": { "amountCents": 121000 } } },
      { "key": { "userId": "f12a…" }, "aggregate": { "count": 512, "sum": { "amountCents": 63300 } } }
    ]
  }
}
```

The resolver passes the `by` enum values straight to the data source's `GroupBy`
(`groupedByField` in `schema.go`); the same `filter` narrows the population before
grouping.

## Time-series

A table declared with the `series` keyword (a TimescaleDB hypertable) gets a
`<name>Series(...)` query in addition to the list/aggregate fields. It's for
time-bucketed rollups: "average value per hour", "sum per day, grouped by the top
two ltree labels of a tag".

### Declaring a series

A `series` block needs exactly one `timestamptz` field marked `time` (the time
anchor, which is also the primary key), and a `value` column the aggregate runs
over. From the parser's own fixtures (`gen/parser/series_test.go`):

```
series Sales {
  recorded_at timestamptz time pk
  group_id    uuid        ->Groups.id
  tag         ltree       hierarchical
  name        text        filter
  value       decimal
  @scoped
  @retain(7d)
  @aggregate(bucket=1h, retain=90d)
  @aggregate(bucket=1d, retain=5y,  from=hourly)
  @aggregate(bucket=1mo, retain=forever, from=daily)
}
```

This emits a `salesSeries(...)` query. The time anchor (`recorded_at`) is the only
column you can timestamp on insert — it's the PK but is kept in the create input
precisely so a series insert can supply the time the point was recorded
(see [Mutations](mutations.md)). The `@retain` / `@aggregate` directives set up
retention and continuous-aggregate tiers; the query side reads the raw hypertable
in v1 (`chooseTier` is a stub) and grows transparently as tiers fill in.

### The series query

`salesSeries` arguments (`seriesField` in `series.go`):

| Arg | Type | Notes |
|-----|------|-------|
| `range` | `SeriesRangeInput!` | `{ start, end }`, both `DateTime!`; start inclusive, end exclusive |
| `bucket` | `String!` | shorthand: `5m`, `1h`, `1d`, `1w`, `1mo`, `1y` (also `30s`) |
| `aggregate` | `SeriesAggregate!` | `avg`, `sum`, `min`, `max`, `first`, `last`, `count` |
| `fill` | `SeriesFill` | `NONE` (default), `LOCF`, `INTERPOLATE` |
| `filter` | `<T>Filter` | the same per-column filter input as the list query |
| `groupBy` | `[SeriesGroupByInput!]` | each `{ column, ltreeDepth }` |

It returns `SeriesResult!` → `{ series: [SeriesGroup!]! }`, where each
`SeriesGroup` is `{ key: String!, points: [SeriesPoint!]! }` and a `SeriesPoint` is
`{ t: DateTime!, v: Float! }`. When there's no `groupBy`, you get a single group
with `key: ""`.

### Bucketing example

Hourly average value over a day:

```graphql
query {
  salesSeries(
    range: { start: "2026-06-19T00:00:00Z", end: "2026-06-20T00:00:00Z" }
    bucket: "1h"
    aggregate: avg
  ) {
    series {
      key
      points { t v }
    }
  }
}
```

```json
{
  "data": {
    "salesSeries": {
      "series": [
        {
          "key": "",
          "points": [
            { "t": "2026-06-19T00:00:00Z", "v": 41.5 },
            { "t": "2026-06-19T01:00:00Z", "v": 39.0 },
            { "t": "2026-06-19T02:00:00Z", "v": 44.2 }
          ]
        }
      ]
    }
  }
}
```

The engine emits `time_bucket(INTERVAL '1 hour', recorded_at)` and
`avg(value)`, restricted to `recorded_at >= start AND recorded_at < end`, with
rows ordered by bucket (`buildSeriesSQL` in `pgxsource_series.go`). The bucket
shorthand `1h` is translated to the Postgres interval `1 hour`
(`bucketToPostgresInterval`).

### Grouping, including ltree-depth grouping

`groupBy` can group on a plain column, or on the **subpath** of an ltree column.
`ltreeDepth: N` groups on `subpath(<column>, 0, N)` — the first `N` labels of the
path — so a `tag` like `campaign.spring.product.widget` rolls up under
`campaign.spring` at depth 2. This is the time-series analogue of the ltree filters
on the read side.

Daily sums, grouped by the top two labels of `tag`:

```graphql
query {
  salesSeries(
    range: { start: "2026-06-01T00:00:00Z", end: "2026-06-08T00:00:00Z" }
    bucket: "1d"
    aggregate: sum
    groupBy: [{ column: "tag", ltreeDepth: 2 }]
  ) {
    series {
      key
      points { t v }
    }
  }
}
```

```json
{
  "data": {
    "salesSeries": {
      "series": [
        {
          "key": "campaign.spring",
          "points": [
            { "t": "2026-06-01T00:00:00Z", "v": 1240.0 },
            { "t": "2026-06-02T00:00:00Z", "v": 1390.5 }
          ]
        },
        {
          "key": "campaign.summer",
          "points": [
            { "t": "2026-06-01T00:00:00Z", "v": 980.0 },
            { "t": "2026-06-02T00:00:00Z", "v": 1102.0 }
          ]
        }
      ]
    }
  }
}
```

The `key` is the joined group value (`formatGroupKey` joins multiple group columns
with `|`); the response is reshaped from the flat SQL rows into one group per key,
points in bucket order (`groupSeriesRows` in `series.go`).

### Gap filling

`fill: NONE` (the default) drops empty buckets. `fill: LOCF` carries the last
observation forward; `fill: INTERPOLATE` linearly interpolates across gaps. These
switch the bucket function to `time_bucket_gapfill` and wrap the aggregate in
`locf(...)` / `interpolate(...)` (`seriesAggregateExpr`), so a contiguous line has
no holes:

```graphql
query {
  salesSeries(
    range: { start: "2026-06-19T00:00:00Z", end: "2026-06-20T00:00:00Z" }
    bucket: "1h"
    aggregate: avg
    fill: LOCF
  ) {
    series { key points { t v } }
  }
}
```

### curl

```sh
curl -s https://omni.example.com/query \
  -H "Authorization: Bearer $OMNI_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "query": "query($r: SeriesRangeInput!) { salesSeries(range: $r, bucket: \"1d\", aggregate: sum) { series { key points { t v } } } }",
    "variables": { "r": { "start": "2026-06-01T00:00:00Z", "end": "2026-06-08T00:00:00Z" } }
  }'
```

### Scoping

A `@scoped` series (like `Sales` above) restricts series rows to the caller's
groups: the SQL builder adds `group_id = ANY($N)` from the resolved group scope
(`GroupScope` in `buildSeriesSQL`). A caller never sees buckets aggregated from
rows outside their scope.

## Dwell (time in value)

Dwell answers "how long did rows rest in each value of this column" — for any
table and any discrete column (`uuid`, `enum`, `text`, `int`, `bool`), with no
DSL marker and no migration. The input is the history the audit trail already
holds, so dwell works retroactively the moment it is queried (bounded by the
hot retention window; detached months live in cold storage, not in the query).

For every table `T` with at least one such column, the query root gains two fields:

| Field | Args | Returns |
|-------|------|---------|
| `<plural>Dwell` | `column: <T>DwellColumn!`, `range: SeriesRangeInput!`, `filter: <T>Filter`, `values: [String!]` | `[DwellGroup!]!` |
| `<plural>Flows` | same | `[DwellFlow!]!` |

`column` selects the value axis (e.g. `STATE_ID`, `ASSIGNEE_ID`); `range` is the
same half-open window series uses (required, capped at 400d — page wider
questions); `filter` is the same `<T>Filter` the list query uses; `values`
whitelists canonical value texts (the generic form of the old funnel's
`stateIds`).

A `DwellGroup` carries `value` (null for the NULL group — live rows holding no
value, which have counts but never dwell), `countNow` (live rows under the same
filter and scope), `touchedInPeriod` (distinct rows that rested here in-window),
`avgSecs` / `p50Secs` / `p90Secs` (window-clipped rests), and `currentAvgSecs`
(how long the current holders have rested — since each one's last entry; not
windowed). A `DwellFlow` carries `from`, `to`, `count`, and `avgSecs` — the mean
*whole* stay in the source before the move (unclipped: a move inside the window
after a long rest reports the rest). Creates (null from), deletes (null to),
and denied attempts are excluded from flows; entry and exit stay inventory
facts the counts carry.

Average dwell before leaving, per state, over August:

```graphql
query {
  ticketsDwell(
    column: STATE_ID
    range: { start: "2026-08-01T00:00:00Z", end: "2026-09-01T00:00:00Z" }
    filter: { kind: { _eq: "bugs" } }
  ) {
    value countNow touchedInPeriod avgSecs p50Secs p90Secs currentAvgSecs
  }
  ticketsFlows(
    column: STATE_ID
    range: { start: "2026-08-01T00:00:00Z", end: "2026-09-01T00:00:00Z" }
    filter: { kind: { _eq: "bugs" } }
  ) {
    from to count avgSecs
  }
}
```

The two halves of a dwell query compile differently, by design: the live counts
use the full filter; the trail scan compiles only top-level ANDed `_eq`/`_in`
leaves on scalar columns into snapshot predicates (an event is kept when either
image touches the population — the involvement semantic). Ranges, LIKE, and
`_or`/`_not` shape live rows only. Tenant isolation rides the standard hooks —
permission authorize plus `@scoped` `GroupScope` injection — exactly like
`Aggregate`/`GroupedBy`; group-less trail rows are never admitted:
tickets are group-scoped. Cost is gated per query (required capped range,
statement timeout), not per schema: the trail scan reads full history below the
window end so entering stays pair exactly.

The ticket funnel widget (`ticketFunnel`) is the workflow-dimensioned view over
this engine: same rests and flows for `Tickets.state_id`, joined to state names,
categories, and workflow rank. garnish binds it like any other frame source.

## How garnish consumes these

garnish binds charts to a series query through `gqlsource.SeriesSource`
(`app/server/gqlsource/series_source.go`). You give it the `QueryField` (e.g.
`"salesSeries"`) and an endpoint + API key; each time the user moves the time range
or changes the bucket, the chart calls `Query` and the source re-issues the
`<series>Series(...)` operation, decoding the `series → points {t v}` shape into
glimmer's `SeriesPoint` values in ascending bucket order. Aggregate-backed widgets
use the sibling `AggregateSource` (`aggregate_source.go`) against
`<plural>Aggregate`. Both go over the same `doGraphQL` POST transport with a bearer
token as the rest of `gqlsource`.

## See also

- [Queries & filtering](queries-and-filtering.md) — the `<T>Filter` reused here, and the ltree read filters.
- [Schema DSL](schema-dsl.md) — the `series` block, `@retain`, `@aggregate`, the `time` anchor.
- [Subscriptions & events](subscriptions-and-events.md) — a series insert fires `<series>.inserted` so a chart can refetch live.
