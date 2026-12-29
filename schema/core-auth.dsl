# Identity, access control, and billing — the primitives every omni install
# has regardless of what is deployed on top of it.

table Users {
  id          uuid     pk  default(gen_random_uuid())
  email       text         unique filter                "Login email"
  name        text     ?   filter                       "Display name"
  password    text     ?   hidden                       "Bcrypt hash, never in GraphQL output"
  kind        enum(human, plugin, service) default('human') "account kind: human (signs in), plugin (a registered plugin's account), service (API key only, no sign-in, narrow roles)"
  plan_id     uuid     ?   ->Plans.id                  "Billing plan; null = no plan (unlimited)"
  billing_group_id uuid ? ->Groups.id                 "Billing group for group-quota; null = derive (single direct membership) or unlimited"
  permission_version int  default(0)                "Bumped whenever the user's grants change or they sign out everywhere; session tokens minted at an older version stop working"
  disabled    bool         default(false) filter      "A disabled account authenticates nowhere: no sign-in, session, or API key"
  created_at  timestamptz  default(now()) sort
}

table Plans {
  id                       uuid  pk  default(gen_random_uuid())
  name                     text      unique  filter
  max_storage_bytes        int       default(-1)   "Maximum B2 storage in bytes; negative = unlimited, 0 = deny-all"
  max_ai_spend_cents_month int       default(-1)   "Monthly AI spend cap in USD cents; negative = unlimited, 0 = deny-all"
  query_budget_ms          int   ?   "Burst budget of query time in ms; null = server default, negative = unlimited"
  query_refill_ms_per_sec  int   ?   "Query-time budget refilled per second in ms; null = server default"

  @timestamps
}

table AiCalls {
  id           uuid         pk  default(gen_random_uuid())
  user_id      uuid             ->Users.id       filter
  group_id     uuid         ?   ->Groups.id      filter   "Billing group stamped at write time; null = no group (excluded from group sums)"
  amount_cents int                               "LLM call cost in USD cents (100 = $1.00)"
  recorded_at  timestamptz      default(now())   sort
}

table StorageDelta {
  id           uuid         pk  default(gen_random_uuid())
  user_id      uuid             ->Users.id       filter
  group_id     uuid         ?   ->Groups.id      filter   "Billing group stamped at write time; null = no group (excluded from group sums)"
  bytes_delta  int                               "Positive = upload, negative = delete"
  recorded_at  timestamptz      default(now())   sort
}

# Query-time ledger rows are summed per minute: several rows may share a user,
# group and minute (a restart, or a retry after a failed write); readers sum them.
table QueryUsage {
  id             uuid         pk  default(gen_random_uuid())
  user_id        uuid             ->Users.id       filter
  group_id       uuid         ?   ->Groups.id      filter   "Billing group at write time; null = no group"
  minute         timestamptz      filter sort               "Start (UTC) of the minute the requests finished in"
  requests       int                                        "Requests counted in this row"
  query_ms       int                                        "Server time charged to the query-time budget, milliseconds"
  plugin_wait_ms int                                        "Time relayed calls waited on a plugin; recorded, not charged, milliseconds"
}

table Groups {
  id          uuid     pk  default(gen_random_uuid())
  name        text         filter
  kind        text         filter  default('user')      "system = seeded by bootstrap; user = created at runtime; personal = one person's own group (ensurePersonalGroup)"
  path        ltree        unique  sort                 "Auto-managed, do not set manually"
  handle      text     ?   unique  filter               "The group's namespace for the tables it declares: lowercase letters and digits, starts with a letter, 2-24 characters; the first set is always allowed, after which it is fixed while the group has a fragment"
  plan_id     uuid     ?   ->Plans.id                  "Billing plan; null = inherit (unlimited)"
  owner_user_id uuid ? ->Users.id filter               "the person a personal group belongs to; null on every other group"
  org_id     uuid ? ->Groups.id filter                "the org a personal group sits directly under; null otherwise"

  @timestamps
  @unique(owner_user_id, org_id)
}

table GroupRoles {
  id          uuid     pk  default(gen_random_uuid())
  group_id    uuid         ->Groups.id
  name        text         filter
  template    text     ?   filter   "Role template this role was instantiated from (<plugin>/<name>); null for hand-made roles"
  origin      uuid     ?            "AccessRequests ticket that created this exception role; null otherwise"

  @timestamps
}

table RolePermissions {
  id             uuid  pk  default(gen_random_uuid())
  group_role_id  uuid      ->GroupRoles.id
  resource       text      filter
  action         text      filter
  effect         text      check(effect in ('allow','deny'))
  conditions     jsonb  ?
}

table Memberships {
  id             uuid  pk  default(gen_random_uuid())
  user_id        uuid      ->Users.id
  group_id       uuid      ->Groups.id
  group_role_id  uuid      ->GroupRoles.id
  origin         text  ?   "null = a person granted it (UI, AccessRequest, CLI); `connection:<name>` = managed by that connection's sync and removed by it"

  @timestamps
}

table GroupMappings {
  id            uuid  pk  default(gen_random_uuid())
  connection    text      filter   "SCIM connection name; matches the scim:<name> service account and the membership origin connection:<name>"
  external_id   text      filter   "IdP-side group id (the SCIM resource id the IdP pushes)"
  external_name text  ?            "IdP-side display name at last sync (informational)"
  group_id      uuid      ->Groups.id     filter   "omni group the external group maps into"
  group_role_id uuid      ->GroupRoles.id         "role granted in group_id to mapped members"

  @timestamps
  @unique(connection, external_id, group_id, group_role_id)
}

table ApiKeys {
  id          uuid        pk  default(gen_random_uuid())
  user_id     uuid            ->Users.id
  key_hash    text            unique
  name        text                                      "Human-readable identifier"
  last_used   timestamptz  ?
  expires_at  timestamptz  ?
  limits      jsonb        ?                            "What the key may do at most, {roles: [role template], groups: [group id]}; null = all that its owner may"
  created_at  timestamptz     default(now())
}

table OAuthIdentities {
  id          uuid         pk  default(gen_random_uuid())
  user_id     uuid             ->Users.id      filter
  provider    text             filter                    "google | microsoft | ..."
  subject     text                                       "Provider stable id (OIDC sub); never the email"
  email       text         ?                             "Email the provider reported at link time (informational)"
  created_at  timestamptz      default(now())
  @unique(provider, subject)
}

table OAuthClients {
  id            uuid         pk  default(gen_random_uuid())
  client_id     text             unique                    "Public client id handed out by dynamic registration (RFC 7591)"
  name          text                                       "client_name the client registered; shown on the consent page and in the audit trail"
  redirect_uris jsonb                                      "Registered redirect URIs: https, or loopback http (any port matches)"
  created_at    timestamptz      default(now())
}

table OAuthGrants {
  id             uuid         pk  default(gen_random_uuid())
  client_id      text             filter                   "OAuthClients.client_id"
  user_id        uuid             ->Users.id      filter
  refresh_hash   text             unique                   "SHA-256 of the current refresh token; rotated on every use"
  code_hash      text         ?   unique                   "SHA-256 of the authorization code; kept after redeeming so a second presentation is recognised as reuse"
  code_challenge text         ?                            "PKCE S256 challenge the code is bound to; null once the code is redeemed"
  redirect_uri   text         ?                            "redirect_uri the code was issued to"
  resource       text                                      "RFC 8707 resource the tokens are for (<origin>/mcp)"
  expires_at     timestamptz                               "Code expiry until redeemed, then the grant's expiry (90 days from the last refresh)"
  revoked_at     timestamptz  ?
  created_at     timestamptz      default(now())
}

table SignupRules {
  id        uuid  pk  default(gen_random_uuid())
  group_id  uuid  ?   ->Groups.id      filter            "NULL = global (applies to every group)"
  domain    text      filter                             "email domain, an exact address, or * for any verified email"
  effect    text      check(effect in ('allow','deny'))
  role_id   uuid  ?   ->GroupRoles.id                    "role granted in group_id on signup; required for a group allow"

  @timestamps
  @unique(group_id, domain, effect)
}

table GroupTemplates {
  id            uuid  pk  default(gen_random_uuid())
  group_id      uuid      ->Groups.id  filter             "Owning group — typically the parent org whose sub-groups consume this template"
  name          text      filter                          "Human-readable identifier; app-side validated unique within group_id"
  description   text  ?

  @audit
  @timestamps
  @scoped
}

table GroupTemplateFields {
  id             uuid  pk  default(gen_random_uuid())
  template_id    uuid      ->GroupTemplates.id  filter
  field_name     text      filter                                 "App-side validated unique within template_id"
  field_type     enum(text,int,decimal,bool,timestamptz,enum,uuid)
  required       bool      default(false)
  default_value  text  ?                                          "Serialized form per field_type"
  enum_values    jsonb ?                                          "Array when field_type=enum"
  display_order  int       default(0)  sort

  @audit
  @timestamps
}

ticket AccessRequests {
  principal_id   uuid      ->Users.id   filter        "Who the access is for: a human or a plugin account"
  group_role_id  uuid  ?   ->GroupRoles.id            "A role request: join this role in group_id"
  grants         jsonb ?                              "A grants request: [{resource, action}], when no role fits"
  origin         enum(human,plugin)  filter           "plugin = filed by the server from a manifest"
}

