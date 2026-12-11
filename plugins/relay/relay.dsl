# Vocabulary owned by the relay plugin (plugins/relay), not by omni.
#
# Relay is the durable postponement-and-retry engine: delayed jobs, cron
# schedules, and (v1, engine table events only) event→job subscriptions.
# Tickets are the human interface; these rows are the machine interface.
# A durable process gets a ticket holding status, progress, ownership, and
# history; relay rows hold attempts, backoff, and next-fire-time, linked by
# ticket_id. The domain plugin that created the ticket owns its semantics
# (states, transitions) — relay never defines workflow, only links and
# reports. There is deliberately no DAG engine: tickets are the graph, and
# chaining happens by handlers publishing events / updating ticket state,
# which relay subscribes to.
#
# ticket_id is a plain uuid with NO foreign key on purpose: relay links to
# tickets but must never own their semantics, and a hard FK would let a
# queue table constrain the ticket lifecycle. Stale ticket ids (ticket
# deleted out from under a queued job) dispatch normally; the terminal
# comment write is best-effort and never fails the job.
#
# This fragment is announced as a PROPOSAL at registration (see PLUGINS.md):
# the server records it and never applies it. An operator approves it via
# POST /schema/apply with "relay" as the fragment. Until then the server
# reports the plugin needs-schema. The plugin's own tables live in its own
# database (RELAY_DATABASE_URL, search pattern) and are created there by
# the plugin's forward-only migrations in store_pg.go — this fragment is
# the shared-vocabulary declaration, not the DDL.

table RelayJobs {
  id               uuid         pk  default(gen_random_uuid())
  handler          text             filter sort                     "Reverse-RPC handler to invoke, e.g. billing.dunning.retry — invoked through /plugin/<handler> with relay's own key"
  body             jsonb            default('{}')                   "Handler payload; always carries the idempotency key the target dedups on"
  run_at           timestamptz      filter sort default(now())      "Earliest fire time for first attempt"
  status           enum(queued,claimed,backing_off,done,dead,cancelled)  filter sort default('queued')  "Claim-then-run: claimed rows re-fire on the next sweep when a crash orphaned them; backing_off rows are parked out of the drain path"
  attempts         int              default(0)                      "Completed attempts so far; the retry budget kills self-retriggering loops"
  max_attempts     int              default(5)                      "Per-job attempt budget; defaults from RELAY_MAX_ATTEMPTS"
  idempotency_key  text         ?   unique filter                   "Natural dedup key: re-enqueueing a queued key is a no-op update, never a duplicate"
  ticket_id        uuid         ?   filter                          "Linked ticket; relay reports terminal state as a comment and owns nothing else about it"
  quiet            bool             default(false)                  "Suppress the terminal-state ticket comment; bulk callers set this by convention"
  last_error       text         ?                                   "Last dispatch failure, for the operator readout"
  next_run_at      timestamptz  ?   filter sort                     "Set while backing_off: theparked row re-enters the drain when now passes this"

  @timestamps
}

table RelaySchedules {
  id             uuid         pk  default(gen_random_uuid())
  name           text             unique filter                     "Converge key: file-declared schedules converge by name, API-created ones survive restarts"
  handler        text             filter                            "Reverse-RPC handler to invoke on each fire"
  body           jsonb            default('{}')                     "Payload template for each fired job"
  cron           text             filter                            "Five-field cron expression, validated at write time — bad exprs fail the call, never fester"
  origin         enum(config,api)  filter default('api')           "Provenance stolen from search's source model: converge owns config rows, never touches api rows"
  enabled        bool             default(true) filter              "Disabled schedules keep their row and history but never fire"
  last_fired_at  timestamptz  ?  sort                              "Last fire time, for the per-schedule last/next readout"
  next_fire_at   timestamptz  ?  filter sort                       "Computed next fire; status reads never mutate it into existence — the sweep writes it when it fires"

  @timestamps
}
