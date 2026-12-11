# Vocabulary owned by the complete-intelligence suite (../mci), not by omni.
# #
# # Requirements, Bugs and Tests are typed kinds declared with the core ticket
# # primitive; AgentSessions is the worker's own transcript store. Omni can
# # serve tickets with none of this present — nothing in the engine names these
# # tables, only comments citing them as examples.
# #
# # This fragment is ANNOUNCED by the mci plugin at registration
# # (plugin.Plugin.Schema), not shipped with omni: the server records it
# # as a proposal and, once approved, converges it like a file in
# # schema/. A fragment is never valid alone — a `ticket` kind extends
# # the core anchor — so it is always validated as part of the merge.

ticket Requirements {
  component       text             filter sort                        "Canonical component path this requirement belongs to (e.g. glimmer/inputs/alert). Denormalized so requirements filter like any other table; sub-requirements inherit their parent's value. Inheritance is component _in [ancestor paths], not a Components tree — there is no Components kind"
  origin          enum(authored,extracted,inherited)  default('authored')  filter  "authored/extracted requirements are top-level (no parent); sub-requirements are Requirements rows parented to another requirement. inherited = also applies to descendant components (matched by the ancestor-path filter)"
  test_ref        text         ?   filter                              "<file>.go:TestName covering this requirement; empty = uncovered. Redundant with validates TicketLinks; kept until sweep's coverage check migrates to links"
  coverage_state  enum(pass,fail,partial,none)  default('none')  filter sort  "Materialized test-coverage roll-up: read as a plain column so the requirements view needs no cross-kind join. Maintained by the coverage recompute (not wired yet); 'none' until then"
  attested        bool            default(false)                     "Human verdict: the product was verified to satisfy this requirement as currently worded. Rewording clears it; code changes do not"
}

ticket Bugs {
  severity        enum(low,medium,high,critical)  ?  filter sort
  requirement_id  uuid  ?   ->Requirements.id  filter            "Requirement this bug was filed against; typed cross-kind relation (physical FK to requirements_data, so `bugs { requirement { origin … } }` reads typed columns)"
  component       text  ?   filter sort                          "Canonical component path this bug is about (e.g. glimmer/inputs/alert), mirroring Requirements.component so both kinds filter the same way over the same vocabulary. That vocabulary is glimmer's generated catalogsnapshot, not a Components table — there is no Components kind, and a third copy of it in the database would only drift. NULLABLE on purpose: a finding that cannot be tied to one component must say so, because a producer forced to invent a value writes a plausible wrong one, and a wrong component fails silently (no error, no badge) where a null is honestly unplaceable"
  repo            text  ?   filter                               "glimmer | garnish — which checkout file_path is relative to"
  file_path       text  ?   filter                               "Repo-relative, slash-separated file the finding is in; null for a bug not tied to one file (a prose or page-composition finding). Named file_path, not path, because the Tickets anchor already owns `path` for the ltree position and the flattened view exposes both"
  filed_by        text  ?   filter                               "human | mci-sweep"
  source          enum(conformance,visual,runtime,human,coverage,consistency)  ?  filter  "Fixer family that HandleBug routes on (the Task.scope analog); data.rule picks the specific move within it (the Task.skill analog). visual = page/render findings (pagecheck); coverage = an uncovered requirement"
  description     text  ?
  data            jsonb     default('{}')                        "Triage side-channel: per-source metadata with no fixed shape — rule, line, message, dedup_key, patch. Deliberately NOT the home for component/repo/path, which are columns above: those three are the cross-repo contract the designer resolves a badge from, and a contract in jsonb is one a typo breaks silently. What stays here is source-specific vocabulary (a conformance rule name means nothing to a visual finding) and workflow output (patch is overwritten on every re-propose, so it is not bug identity)"
}

ticket Labels {
  premise         text                                            "Evidence passage, quoted verbatim — the source the claim was judged against"
  hypothesis      text                                            "Claim under judgment, quoted verbatim"
  stored_label    enum(entailment,neutral,contradiction)  filter sort  "Label the dataset currently carries"
  model_label     enum(entailment,neutral,contradiction)  filter sort  "Label the scorer predicted"
  confidence      decimal  ?  filter sort                          "Scorer confidence 0-1 for model_label"
  stratum         text  ?  filter sort                             "Variance cell: synthesising operator (verbatim, paraphrase, denied, …)"
  domain          text  ?  filter sort                             "First three path segments of source, the (op, domain) cell axis"
  source          text  ?  filter                                  "Originating document the pair was derived from"
  training_set    text  ?  filter                                  "Scored set the disagreement was found in (B-hold-v2, B-train-v2, …); train and holdout rows are different instruments"
  scorer          text  ?  filter                                  "Model id that disagreed (C:/tmp/ck-v3, …)"
  family          text  ?  filter               default('claim-compare')  "Ten-family grid family; claim-compare today, claim-select/rewrite/… next"
  pair_kind       text  ?  filter                                  "Human word for the pair shape (supported, overspecified, unrelated, contradicted)"
  filed_by        text  ?  filter                                  "human | mci-train"
  description     text  ?
  data            jsonb     default('{}')                         "Side-channel only: dedup_key, prev_label audit trail. Never the home for the columns above — a contract in jsonb is one a typo breaks silently"
}
ticket Tests {
  test_ref     text          filter                              "<file>.go:TestName"
  state        enum(pass,fail,unknown)  default('unknown')  filter
  last_run_at  timestamptz ? sort
}

ticket SftTrainings {
  dataset               text     filter sort   "Training dataset file under train/ (e.g. train_v4.jsonl) - the run's identity, with base"
  base                  text     filter sort   "Base model id (e.g. Qwen3.5-2B)"
  out_dir               text     filter sort   "Model output dir (e.g. train/out/sft_v5)"
  min_class_accuracy    decimal  default(0.80)  filter sort  "Adopt floor a human sets at filing: the measured worst class must clear it"
  holdout               text  ?  filter sort   "Holdout file produced at the holdout stage; null until split"
  baseline_compile      decimal  ?  filter sort  "Base-model compile rate on the holdout - the floor to beat; null until baseline"
  baseline_score        decimal  ?  filter sort  "Base-model mean score on the holdout; null until baseline"
  tuned_compile         decimal  ?  filter sort  "Tuned-model compile rate on the holdout; null until comparing"
  tuned_score           decimal  ?  filter sort  "Tuned-model mean score on the holdout - the adopt guard compares this; null until comparing"
  worst_class           text  ?  filter sort   "Lowest-accuracy class at comparing; the adopt guard names it on failure"
  worst_class_accuracy  decimal  ?  filter sort  "Its accuracy; null until comparing"
  misfits_open          int  ?  filter sort  default(0)  "Labels tickets awaiting adjudication at the misfits gate"
  train_set             text  ?  filter   "Training file the next arm trains on: the dataset at filing, the relabelled file after misfits"
  job_key               text  ?  filter   "GPU-queue key of the job in flight for the current state; null when nothing is queued"
  baseline_eval         text  ?           "Per-row eval JSONL of the base side (holdout rows with task_id, family, stratum, exact)"
  tuned_eval            text  ?           "Per-row eval JSONL of the tuned side; the pair McNemar reads"
  description           text  ?   "Run notes"
  data                  jsonb    default('{}')  "Side-channel only: row-file hashes, gate history, driver scratch. Never the home for the columns above - a contract in jsonb is one a typo breaks silently"
}

table HoldoutScores {
  id          uuid     pk  default(gen_random_uuid())
  group_id    uuid         ->Groups.id  filter                 "Required by @scoped"
  run_id      uuid         ->SftTrainings.id  filter           "The SFT run this score belongs to; typed FK so a page binds scores by run"
  side        enum(base,tuned)  filter sort                    "Which model was scored on the holdout"
  family      text         filter sort                          "Lake-envelope family the rows belong to (claim-compare, triage, widget, …)"
  stratum     text         filter sort                          "Variance cell within the family; the unit the strategy plans and reports in"
  n           int                                               "Holdout rows in the cell"
  hits        int                                               "Rows the model got right by the family's rule"
  accuracy    decimal      sort                                 "hits / n, materialized so a Tree sorts without arithmetic"
  compile     int      ?                                        "Widget family only: rows that compiled; null for every other family"
  mean_score  decimal  ?                                        "Widget family only: mean sidecar score; null elsewhere"
  data        jsonb        default('{}')                        "Side-channel: misses sample, scorer version. Never the home for the columns above"

  @timestamps
  @scoped
}

ticket Objectives {
  description   text         ?                                                    "One-sentence purpose plus the children roll-up, rewritten as children change"
  metric        text             filter                                          "Reader name producing the value (local-fix rate, busy share, kept tests per GPU-hour, open findings, recall, uptime)"
  target        decimal  ?   filter sort                                        "Goal line; null = no target set yet rather than zero"
  direction     enum(above,below)  default('above')  filter                     "Which side of target counts as met: above = current at or above target, below = at or below"
  span          text         ?                                                    "Trailing span the reader aggregates over (e.g. 7d); free text because readers define their own spans. Named span, not window: window is a Postgres reserved word and the engine emits bare identifiers"
  current       decimal  ?   sort                                                "Materialized last sample so cards and state flips need no join; null = no sample landed yet and no transition may fire"
}

series ObjectiveSamples {
  recorded_at   timestamptz time pk default(now())
  objective_id  uuid        filter  ->Objectives.id                   "Sampled objective; typed FK so samples read their objective's columns"
  value         decimal
  @retain(90d)
}

table AgentSessions {
  id             uuid  pk  default(gen_random_uuid())
  group_id       uuid      ->Groups.id  filter                    "Required by @scoped"
  user_id        uuid      ->Users.id  filter abac                "Who ran the session"
  task           text                                             "The user's ask, verbatim"
  transcript     jsonb     default('[]')                          "Ordered messages incl. tool calls"
  outcome        enum(first_try,multi_step,failed)  filter sort   "multi_step/failed feed hard-example mining"
  model          text  ?                                          "Model identifier that served the session"
  input_tokens   int   ?
  output_tokens  int   ?
  audio_file_id  uuid  ?   ->Files.id                             "Raw voice recording when the session was spoken — training data for the audio fine-tune"
  voice_transcript text ?                                         "What the ears model heard; corrections against it are labeled ASR training pairs"
  context        jsonb     default('{}')                          "Selection context at capture (component path, widget id, page)"

  @audit
  @timestamps
  @scoped
}

# Row history for plugin-converged rows. A rename block is a standing
# fact ("X used to be called Y"), evaluated against actual rows at
# apply time — absent old rows means the UPDATE matches nothing, so
# directives never sequence and survive version skips. The planner
# runs them after all DDL in the same transaction.
rename WorkflowStates {
  match ticket_kind labels name changes_requested
  set   name malformed category dropped state_type dropped
  since "1.1"
}

