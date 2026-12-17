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

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/warehouse"}
filter: {"component": {"_in": ["plugins", "plugins/warehouse"]}}
```
