# Compliance audit trail — engine core, never a plugin.
#
# AuditEvents is the server-owned, append-only trail every mutation, denial,
# and admin/auth event lands in. The GUI binds it like any other DSL table,
# but the SERVER is its sole writer: bootstrap grants system_admin read only
# (no insert/update/delete to any role), and the engine writes through SQL
# underneath GraphQL, publishing the same <resource>.<action> events a
# GraphQL mutation would so subscriptions fire.
#
# PLUGIN BOUNDARY (v2 reservation): product plugins will eventually need
# domain-narrative rows ("mci triaged bug X"). When that append API is built,
# the server forces actor to the caller's own verified identity (the
# reverse-RPC identity-envelope pattern), sets origin to plugin-annotated,
# and plugins can never modify, delete, or write as anyone else. Until then
# the origin column exists and nothing more — plugin-side audit writes are
# refused; point here. See cmd/omni/audit.go.
#
# PARTITIONING + RETENTION: HIPAA-scale retention on an unpartitioned table is
# a future outage, so the table is RANGE-partitioned by month on occurred_at
# from day one. The DSL has no partition syntax, so the DSL table below is
# the logical shape self-migrate creates; cmd/omni/audit.go's
# ensureAuditPartitions converts it to a partitioned table idempotently on
# boot, pre-creates three months, and DETACHes partitions older than the
# retention window (default 7 years, via AUDIT_RETENTION_YEARS) — never
# DELETE-sweep a compliance table. DETACH is phase one of a lifecycle shared
# with the backup strategy: a detached auditevents_YYYY_MM table is the
# pending-archival queue for the omni-backup agent (cmd/omni-backup/audit.go),
# which dumps it to CSV, uploads it to B2, verifies, and only then drops it
# locally, pruning B2 past AUDIT_ARCHIVE_RETENTION_YEARS (default 7, same as
# hot). Total retention is bounded at every layer.
#
# INDEXING: forensic reads go by resource/time — resource_type, resource_id,
# occurred_at carry btree indexes via filter/sort. before/after are jsonb
# WITHOUT GIN (the migration emitters skip GIN on this table's JSONB
# columns): index bloat on append-only JSON is pure cost.
#
# READS: write capture has no opt-out (an audit trail with holes is
# decoration). Read capture is gated by the @audited directive (default off):
# full read-accounting is what HIPAA wants for ePHI, but recording every read
# of every table is a write-amplification footgun. This table itself is NOT
# @audited — status reads never mutate, so viewing the trail writes nothing.

table AuditEvents {
  id          uuid         pk  default(gen_random_uuid())
  occurred_at timestamptz      default(now()) sort                 "Event time; partition key, sort order"
  actor_id    text         ?   filter                              "users.id, plugin identity, or system principal"
  actor_kind  text         ?   filter                              "human | plugin | system"
  actor_name  text         ?   filter                              "Plugin name when actor_kind=plugin; display name otherwise"
  action      text             filter                              "create | update | delete | read | login | deny | ... (open vocabulary)"
  resource_type text           filter                              "Lowercased table/resource name"
  resource_id text         ?   filter                              "Affected row id as canonical 36-char UUID string; null when none"
  group_id    uuid         ?   filter                              "Tenant scope when known; no FK — audit history outlives groups"
  before      jsonb        ?                                       "Pre-mutation snapshot (updates/deletes); secrets redacted"
  after       jsonb        ?                                       "Post-mutation snapshot (creates/updates); secrets redacted"
  result      text             default('ok') filter check(result in ('ok', 'denied'))  "ok | denied (reason in message)"
  message     text         ?                                       "Denial reason, login failure cause, or operator context"
  source      text         ?   filter                              "graphql | direct | ws | auth | admin"
  request_ip  text         ?                                       "Remote IP for auth/admin events"
  origin      text             default('engine') filter check(origin in ('engine', 'plugin-annotated'))  "engine = server-captured; plugin-annotated reserved for the v2 append API"
  via_id      text         ?   filter                              "Plugin identity that made this change for the actor under a delegated token; null otherwise"
}
