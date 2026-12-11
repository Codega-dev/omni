# Owned money vocabulary. The plugin announces this as its fragment in the
# registration frame; it is a PROPOSAL until an operator approves it via
# /schema/apply with the plugin name as the fragment, and the server never
# applies it on its own. Until the applied fragment matches, the server
# reports the plugin needs-schema — its own finding, not the plugin's claim.
#
# Migration stays the server's job: this file declares vocabulary, never DDL.
# Converge (seed rows by natural key through the public API) lives in main.go.

table JournalEntries {
  id          uuid         pk  default(gen_random_uuid())
  memo        text         ?                        "Human description of the entry"
  period      text             filter               "Fiscal period, YYYY-MM"
  lines       jsonb                                 "Array of {account, debit, credit}; must balance to zero"
  idem_key    text         ?   unique               "Idempotency natural key; re-posts return the original row"
  ticket_id   uuid         ?   filter               "Durable process tracking this entry, when relay-driven"
  posted_by   text         ?                        "users.id the server vouched for at post time"

  @timestamps
}

table CustomerInvoices {
  id          uuid         pk  default(gen_random_uuid())
  number      text             filter               "Invoice number, unique per issuer"
  issuer      text             filter               "Who issued it (billing provider id or manual)"
  issue_date  timestamptz                           "When issued"
  due_date    timestamptz      ?                     "When payable"
  currency    text                                   "ISO 4217 code"
  total       decimal                                "Must equal the sum of ubl lines"
  ubl         jsonb        ?                        "Canonical UBL Invoice document; built from lines when absent"
  status      text             default('draft') filter "draft | issued | paid | void"
  ticket_id   uuid         ?   filter               "Durable process tracking this invoice, when relay-driven"

  @timestamps
}

table VendorBills {
  id          uuid         pk  default(gen_random_uuid())
  number      text             filter               "Vendor invoice number, unique per vendor"
  vendor      text             filter               "Vendor id or name"
  issue_date  timestamptz                           "When issued"
  due_date    timestamptz      ?                     "When payable"
  currency    text                                   "ISO 4217 code"
  total       decimal                                "Must equal the sum of lines"
  ubl         jsonb        ?                        "Canonical UBL Invoice document when supplied upstream"
  status      text             default('draft') filter "draft | approved | scheduled | paid | void"
  ticket_id   uuid         ?   filter               "Durable process tracking this bill, when relay-driven"

  @timestamps
}

table ExpenseReports {
  id          uuid         pk  default(gen_random_uuid())
  employee    text             filter               "users.id of the claimant"
  period      text             filter               "Fiscal period, YYYY-MM"
  lines       jsonb                                 "Array of {description, amount, category}"
  total       decimal                                "Must equal the sum of lines"
  status      text             default('submitted') filter "submitted | approved | rejected | paid"
  ticket_id   uuid         ?   filter               "Durable process tracking this report, when relay-driven"

  @timestamps
}
