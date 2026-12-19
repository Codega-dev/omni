# Mutation idempotency ledger. The server is the only writer: resolvers
# record (user, operation, client key) → result rows so retried mutations
# return the original result instead of re-applying. Clients must never
# write here directly (denied by hook); keys never cross principals
# (user_id scopes every lookup). Rows older than 24h are treated as
# misses; operators prune them with: DELETE FROM idempotencykeys WHERE
# created_at < now() - interval '7 days'.
# The server also records each used signing proof here (operation
# signing.proof): the primary key is what makes a proof single use.

table IdempotencyKeys {
  key        text  pk                                          "Compound: user_id + NUL + operation + NUL + client key (client key max 128 chars)"
  user_id    uuid      ->Users.id  filter                      "Owning principal; lookups always scope here"
  operation  text      filter                                  "GraphQL mutation field, e.g. updateTickets"
  result     jsonb     default('{}')                           "Stored mutation result row"
  created_at timestamptz  default(now()) sort
}

# Observed plugin state, merged with the desired-state roster. One row per
# plugin name: the server is the only writer (registration socket events
# for the observed half, operator lifecycle endpoints for the desired
# half), and GraphQL clients — notably the plugins page — read both halves
# from this single row, so a switch and its liveness can never disagree
# the way the old split roster did.
#
# Desired half (operator-owned; plugins page toggles, supervisor and
# provision converge toward):
#   enabled         the operator switch — the server registers a disabled
#                   plugin dark (recorded, never routed); supervisors stop
#                   its unit as a courtesy, not as the enforcement
#   approved        the trust verdict — pending | approved | rejected. A new
#                   registration lands pending; a packaged plugin (roster
#                   drop-in or baseline seed) is trusted at install under
#                   the default PLUGIN_TRUST=packaged policy, and
#                   PLUGIN_TRUST=manual leaves every row pending. The
#                   supervisor starts only approved plugins, the server
#                   routes nothing to anything else, and rejected rows hide
#                   from the standard plugins list. A rejected verdict is
#                   operator-owned like enabled: seeds, drop-ins and
#                   announcements never overwrite it, and upgrades never
#                   reset it.
#   package/unit    install facts from the plugin's roster drop-in (RPM
#                   package + systemd unit). NULL for externally managed
#                   plugins (mci, hand-run bridges): nothing supervises or
#                   converges them, they just report. Only rows carrying
#                   both are installable.
#   desired_version pinned package version; "" tracks the repo's latest
# Observed half (server-owned; registration socket + heartbeats):
#   connected/handlers/mode/status/... as below.
# Name is the stable cross-install identity (drop-ins, units, SDK
# announcements all use it) and stays unique; id is the row identity
# every API contract addresses.

table Plugins {
  id                  uuid         pk  default(gen_random_uuid())
  name                text             unique filter        "Roster short id the plugin announced (git, wiki, mci, ...)"
  identity            text         ?                        "users.id the registration authenticated as"
  version             text         ?                        "Build version the plugin reported"
  handlers            jsonb        ?                        "Reverse-RPC handler names, JSON array"
  mode                text         ?                        "Registration mode (exclusive | load_balance)"
  status              text         ?   filter                "What the plugin says about itself: ready | needs-configuration"
  status_message      text         ?                        "Why status is not ready (missing config, etc.); empty when ready"
  proposed_schema     text         ?                        "DSL vocabulary the plugin announced it owns. A PROPOSAL: the server records it and never applies it — an operator approves via /schema/apply with the plugin name as the fragment"
  declared_permissions  jsonb        ?                        "Manifest the plugin announced (permissions.txt): JSON array of {resource, action}. Compared with what plugin:<name> holds; unmet need reports needs-permissions"
  declared_roles        jsonb        ?                        "Role templates the plugin announced (roles.txt): JSON object of name to grants array. Instantiated per group by /plugins/enable"
  config_schema       text         ?                        "Owned-configuration schema the plugin announced (JSON array of fields). Cached verbatim; the plugin is the authority, so the latest announcement wins"
  config              jsonb        ?                        "Redacted current config values the plugin announced (JSON object). Secrets never leave the plugin process — see config_secrets_set"
  config_secrets_set  jsonb        ?                        "Secret config fields currently holding a value (JSON object of name to true)"
  connected           bool             default(false)       "Registration socket open right now"
  enabled             bool             default(true)        "Operator switch: the server registers a disabled plugin dark (recorded, never routed); the plugins page toggles it"
  approved            text             default('pending') filter  "Trust verdict: pending | approved | rejected. New registrations land pending; packaged plugins are trusted at install under the PLUGIN_TRUST=packaged policy; only approved plugins start, route, and show"
  packaged            bool             default(false)       "Trusted at install: the roster marked it packaged under PLUGIN_TRUST=packaged. A packaged plugin's fragment keeps plain table names; any other plugin fragment names its tables <plugin>_<Table> (rule 5)"
  enroll_token_hash   text         ?                        "SHA-256 hex of the one-time enrolment token (POST /plugin/enroll); the raw token is shown once at mint and never stored"
  enroll_expires_at   timestamptz  ?                        "When the enrolment token stops working (mint + 24h); consumed or expired tokens are cleared with the hash in the same statement"
  rejected_attempts   int              default(0)         "Refused re-registrations since the verdict turned rejected; bumped quietly, no event"
  last_rejected_at    timestamptz  ?  sort                "Last refused re-registration attempt; null when never refused"
  package             text         ?                        "RPM package providing this plugin (roster drop-in). NULL when externally managed — not installable, never converged"
  unit                text         ?                        "Systemd unit for this plugin (roster drop-in). NULL when externally managed"
  desired_version     text         ?                        "Pinned package version; empty tracks the repo's latest. Distinct from version below, which is what the build reports"
  first_registered_at timestamptz      default(now())
  last_registered_at  timestamptz      default(now())
  last_seen_at        timestamptz      default(now()) sort  "Last register, heartbeat, or clean disconnect"
}

series PluginHealth {
  recorded_at timestamptz time pk default(now())
  plugin      text        filter               "Plugin name (Plugins.name)"
  metric      text        filter               "cpu = percent of one core; rss = resident set bytes"
  value       decimal
  @retain(30d)
}

