# Owned warehouse vocabulary. The plugin announces this as its fragment in the
# registration frame; it is a PROPOSAL until an operator approves it via
# /schema/apply with the plugin name as the fragment, and the server never
# applies it on its own. Until the applied fragment matches, the server
# reports the plugin needs-schema — its own finding, not the plugin's claim.
#
# Migration stays the server's job: this file declares vocabulary, never DDL.

table MetricPoints {
  id          uuid     pk  default(gen_random_uuid())
  group_id    uuid     ->Groups.id filter                "Who may read this point"
  dataset     text     filter                            "Dataset name from the datasets file"
  metric      text     filter                            "What is counted, e.g. samples"
  day         date     filter sort                       "The day, or the first day of its week or month"
  period      enum(day, week, month) default('day') filter "What day stands for"
  customer    text     default('') filter
  product     text     default('') filter
  sample_type text     default('') filter
  scanner     text     default('') filter
  region     text     default('') filter
  state       text     default('') filter
  country    text     default('') filter
  value       decimal                                    "The total for this key"

  @unique(dataset, metric, day, customer, product, sample_type, scanner, region, state, country)
  @scoped
  @timestamps
}

table WarehouseRuns {
  id            uuid      pk  default(gen_random_uuid())
  group_id      uuid      ->Groups.id filter             "The dataset's group when the run started"
  dataset       text      filter                         "Dataset name"
  period        enum(day, week, month) default('day')     "The dataset's period"
  config_hash   text      default('')                    "Hash of the dataset's configuration; a change forces a full load"
  started_at    timestamptz sort
  finished_at   timestamptz
  outcome       enum(ok, error) filter
  rows_read     int       default(0)
  rows_written  int       default(0)
  rows_deleted  int       default(0)
  data_through  date      ?                              "Latest day in the source; null when it had no rows"
  detail        text      ?                              "Why a run failed"

  @scoped
}
