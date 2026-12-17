# plugins / warehouse

Part of [plugin context pages](../index.md). An official omni plugin that
loads summary datasets (configuration) and serves the `MetricPoints`
and `WarehouseRuns` tables. Not every omni instance has the data team's
datasets; every instance that does enables it in the plugins roster.

## Purpose

The warehouse plugin syncs daily metric totals into group-scoped tables.
It reads only summary exports or views the data team publishes: one row
per day (or week, month) per combination of filter values, with totals.
It never reads raw tables. Its later tasks add the CSV source reader,
the store, the sync and the schedule; this task ships the module, its
fragment, roles, configuration and datasets file.

## Tables

- `MetricPoints` — one row per day (or week, month) per combination of
  filter values and metric, with the total for the key. `period`
  (`day`, `week`, `month`) says what `day` stands for.
- `WarehouseRuns` — one row per dataset sync run: the dataset name,
  its period, a config hash (a change forces a full load), the run's
  timestamps and outcome, row counts, and `data_through` (latest day
  in the source; null when it had no rows) plus `detail` (why a run
  failed).

`MetricPoints` carries one composite unique, on
`dataset, metric, day, customer, product, sample_type, scanner, region,
state, country` — one row per key. The filter columns (`customer`,
`product`, `sample_type`, `scanner`, `region`, `state`, `country`)
default to `''`: Postgres treats nulls as distinct in a unique
constraint, and a null would let a re-sync add a second row for the
same key.

## Access

Both tables are `@scoped`: a caller sees only rows of the groups they
belong to. The roles declare the two tenant templates, `[warehouse_user]`
and `[warehouse_admin]` (the same grants: `read metricpoints`,
`subscribe metricpoints`, `read warehouseruns`). No role may write or
delete either table; only the plugin writes them.

## Configuration

The plugin reads its ini (production `/etc/omni/warehouse-plugin.ini`,
dev fallback to `configs/warehouse-plugin.ini`; the environment is
ignored for these keys):

- `OMNI_ENDPOINT` — the omni GraphQL endpoint (default
  `http://localhost:8080/query`).
- `WAREHOUSE_DATASETS_FILE` — path to the datasets file (default
  `/etc/omni/warehouse-datasets.json`).
- `WAREHOUSE_SYNC_HOUR` — hour of day, UTC, 0 to 23 (default 6).
- `WAREHOUSE_WINDOW_DAYS` — days to cover in a run, 1 to 366 (default
  14).

A value that is not a whole hour from 0 to 23, not a whole number of
days from 1 to 366, or a `WAREHOUSE_DATASETS_FILE` that is not an
absolute path makes the whole config invalid: the field keeps its
default and the reason is returned, so the plugin registers as
needs-configuration with that reason on the registration row.

## Datasets file

The datasets file is a JSON array of dataset objects, named by the
`WAREHOUSE_DATASETS_FILE` key. Each dataset has `name`, optional
`metric`, `group_id`, optional `period`, and a `source`. Column keys:
`day`, `value`, `metric`, `customer`, `product`, `sample_type`,
`scanner`, `region`, `state`, `country`. A column value names a CSV
header, or is `#<n>` for the n-th column counted from 1 (the real
export's count column has a blank header). The group existence is not
checked here.

The reasons, in order: the file is missing
(`no datasets configured: <path> does not exist`); a read error
(`<path>: <error>`); a decode failure or data after the array
(`<path>: not a valid datasets file: <error>`); an empty array
(`no datasets configured in <path>`); per dataset (n counted from 1,
first failing check only): name not matching
`^[a-z][a-z0-9_]{0,62}$`;
`dataset "<name>": name repeats dataset <m>`;
`group_id` not a UUID;
`period` not empty and not `day`, `week` or `month`;
`source.kind` missing or not `file` (`source kind "<kind>" is not built
yet` for other kinds);
`source.path` empty or not absolute;
a column key outside the list;
a column value empty after trimming;
a column value starting with `#` but not `#<n>` with n from 1;
`columns` not mapping `day` and `value`;
no metric and no `metric` column;
metric and a `metric` column both.

Valid datasets are returned normalized: `period` empty becomes `day`,
`group_id` lower-cased, `metric` trimmed.

The file is read once at start; an edit takes effect after the plugin
restarts (Restart on the plugins page). Removing a dataset stops its
sync and keeps its rows, which an operator deletes by hand.

Only the `file` (CSV) source kind is built; `redshift` and `athena`
wait for the data team's views and a read-only login.

Invented example (the valid case, also used in the tests):

```json
[{"name": "sample_counts", "metric": "samples", "group_id": "3f2a9c4e-8b1d-4e6f-a2c7-5d9e0b1f4a6c", "period": "month", "source": {"kind": "file", "path": "/var/lib/omni-warehouse/sample-counts.csv", "columns": {"customer": "Company Name", "sample_type": "Sample Type", "day": "Created At Month", "value": "#4"}}}]
```

## CSV source

A CSV source is a file export read by the `source` package. Accepted shape:
a UTF-8 file, optionally with a leading byte-order mark; a header row on
line 1; data records with comma separation and lazy quotes off. Header names
are compared after trimming spaces and ignoring case. A column may be
selected by header name or by `#<n>` (the n-th column, 1-based).

Rules:
- The file is opened and parsed on every read; an open failure is
  `<path>: <os error>`.
- A leading UTF-8 byte-order mark is stripped once. `encoding/csv` reads the
  rest (comma separator, `LazyQuotes` off, `FieldsPerRecord` -1); a
  `csv.ParseError` becomes `<path>: line <n>: <its Err>`. Blank lines are
  skipped. An empty file is `<path>: no header row`.
- The first record is the header. Header names are compared after trimming
  spaces, ignoring case.
- Mappings resolve on every call: `#<n>` is the n-th column; `n` above the
  column count is `<path>: column "<key>": the header has <m> columns`. Any
  other value names the one header equal to it after trimming and ignoring
  case; no match is `<path>: column "<key>": no header "<value>"`; several
  matches are `<path>: column "<key>": header "<value>" appears <k> times; map
  it by #<n>`.
- A data record with a field count differing from the header's is
  `<path>: line <n>: <k> fields, the header has <m>`.
- Day: the cell trimmed, parsed by the first matching layout of
  `2006-01-02 15:04:05`, `2006-01-02T15:04:05Z07:00` and `2006-01-02`;
  the calendar date as written is used, ignoring time of day and offset.
  Period `week` moves the day to that week's Monday; `month` to the first
  of the month. A blank or unparsable day is
  `<path>: line <n>: column "day": not a date`.
- Value: the cell trimmed, every comma removed, parsed with
  `strconv.ParseFloat`. A blank cell skips the record. An unparsable value,
  NaN or infinity is `<path>: line <n>: column "value": not a number`. Zero
  and negative values are kept.
- Metric: the mapped `metric` cell trimmed, or the `metric` argument when no
  metric column is mapped. A blank metric cell is
  `<path>: line <n>: column "metric": blank`.
- Dimensions: each mapped cell trimmed; an unmapped dimension or blank cell
  is `""`. A mapped cell that is not valid UTF-8 is
  `<path>: line <n>: column "<key>": not UTF-8`.
- Records sharing an aligned day, metric and dimensions are summed in file
  order.
- `through` is the latest aligned day among records that produced a value,
  whatever `since` is; zero when there are none.
- `points` holds one point per key whose aligned day is on or after `since`
  (a zero `since` means all), sorted by day, then metric, then Customer,
  Product, SampleType, Scanner, Region, State, Country.
- A file with a header and no data records returns no points, a zero
  `through` and no error.
- `ctx.Err()` is checked every 1000 records.

## Sync

Each dataset sync re-reads a trailing window every run, because late data
changes recent days. The window is the UTC calendar date of the run's start
time minus `WAREHOUSE_WINDOW_DAYS` days (14 by default). For period `week`
the start moves back to that date's Monday and for `month` to the first of
its month. The source is read from that date at 00:00 UTC, and stored points
are listed from that day on.

A full load treats the whole dataset as the window, reading the source from
a zero time and listing every stored point. It happens when the dataset has
no `ok` run yet, or when its configuration hash (the first 16 hex characters
of the SHA-256 of its JSON encoding) differs from that of its last `ok` run.
A changed group, period, metric, path or column mapping therefore restates
the whole dataset; updates also move stored points to the dataset's current
group and period, so no reader keeps access through an old group.

Inside the window the source is the truth: a stored key the source lacks is
deleted. Days before the window are never touched, except in a full load. A
source that returns no points while omni holds points in the window is
treated as a broken export: the run ends as `error` and nothing changes. A
source with no points and no stored points records an `ok` run with no
writes.

Writes are ordered: one bulk `Insert` of all new keys in the source's order,
then one `Update` per changed stored point, then one `Delete` per stored key
the source lacks in stored order. A key is updated when its value differs
after rounding both values to 6 decimal places, or when its stored group or
period differs from the dataset's; rounding hides floating-point noise. A
write error stops the run as `error` with the counts so far, and the next
run compares again and converges. If two processes overlap, the table's
unique key refuses a duplicate insert, that run records an error, and the
next run converges.

Every run is recorded in `WarehouseRuns` with the dataset name, group,
period, config hash, start and finish times, outcome (`ok` or `error`),
rows read, rows written (inserted plus updated), rows deleted, `data_through`
(the latest day in the source, or null when it had no rows) and a detail
message (cut to 500 bytes) explaining a failure. The run is recorded even if
the context is cancelled, with a 10 second timeout of its own.

## Schedule

The plugin checks the datasets at start and at the top of every hour.
A dataset is due when it has no `ok` run, or its last `ok` run started
before the latest `WAREHOUSE_SYNC_HOUR`:00 UTC at or before now. A
failed or missed sync (omni down, tables not yet applied) is retried at
the next hourly check; a `LastOK` error counts as due, and the sync
then records the error. In one check, due datasets sync one after
another in file order. One sync runs per dataset at a time: a check
skips a dataset already syncing.

## Handler

`warehouse.sync` starts a dataset sync and replies at once, because a
relayed call has 30 seconds and a full load can take longer.

- Request: `{"dataset": "<name>"}`; unknown fields are ignored.
- Reply: `{"dataset": "<name>", "started": true}`.
- Refusals: `BAD_REQUEST` when the body is not `{"dataset": "<name>"}`
  (or the name is empty after trimming); `NOT_FOUND` when no configured
  dataset has that name; `BUSY` when that dataset is already syncing.

The sync runs on the plugin's run context, so it outlives the call. The
outcome is read from `WarehouseRuns` — the run row it records — not
from the reply. Only `warehouse_admin` may invoke it: the engine checks
the `invoke` grant before the call reaches the plugin.

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/warehouse"}
filter: {"component": {"_in": ["plugins", "plugins/warehouse"]}}
```
