# Vocabulary owned by the auth plugin (plugins/auth), not by omni.
#
# The auth plugin owns *issuance*: resolving a verified external identity
# (OIDC, email OTP, Active Directory, local password) to a core Users row
# and asking the server to mint the bearer. The server owns validation
# (Issuer secret, Authenticator, permission_version staleness) and the
# core identity tables (Users, ApiKeys, OAuthIdentities, SignupRules,
# Memberships) — this fragment only declares the plugin's own operational
# rows, which live in the plugin's own database (AUTH_DATABASE_URL, relay
# pattern) and are created there by the plugin's forward-only migrations.
#
# This fragment is announced as a PROPOSAL at registration (see PLUGINS.md):
# the server records it and never applies it. An operator approves it via
# POST /schema/apply with "auth" as the fragment. Until then the server
# reports the plugin needs-schema. Stub tables (factors, recovery codes,
# local credentials) ship disabled and unimplemented until a customer asks.

table AuthConnections {
  id          uuid         pk  default(gen_random_uuid())
  name        text             unique filter                   "Stable connection id; also the OAuthIdentities.provider value, e.g. google, entra, email, ad"
  type        enum(oidc,email,ad,local,totp,webauthn,saml) filter "Driver family. ad covers Active Directory (LDAP bind now, Kerberos SSO later). totp/webauthn are second factors; saml/local are reserved stubs"
  enabled     bool             default(false) filter           "Disabled connections never render on the login page and refuse starts"
  config      jsonb            default('{}')                   "Driver config: issuerURL/clientID per OIDC; url/baseDN/bindDN per AD; ttl/otpLength per email"

  @timestamps
}

table AuthChallenges {
  id            uuid         pk  default(gen_random_uuid())
  connection_id uuid             ->AuthConnections.id  filter  "Which driver issued the challenge"
  email         text             filter                            "Lowercased target address; OTPs are email-scoped"
  otp_hash      text                                           "SHA-256 hex of the random code; plaintext never persists"
  purpose       enum(login,second_factor)  default('login')       "login = first factor; second_factor = pre-authed 2FA step (5-min pre-auth token, not a session)"
  attempts      int              default(0)                        "Failed verifies; exhausted challenges are deleted"
  expires_at    timestamptz      filter sort                       "10 minutes for login OTPs, 5 for second-factor"

  @timestamps
}

# STUB (Phase 4, unimplemented): quarantined password hashes. Deliberately
# NOT Users.password — the core column stays legacy-hidden and unread.
# Default OFF; enabling requires explicit operator opt-in.
table AuthCredentials {
  id            uuid  pk  default(gen_random_uuid())
  user_id       uuid      unique filter   "Core Users row; plain uuid, no FK — the plugin links but never owns user semantics"
  hash          text                          "Argon2id encoding with embedded params + salt (RFC 9106); versioned for upgrades"
  algo_version  int       default(1)          "Bump to rehash on next successful verify"

  @timestamps
}

# STUB (Phase 4, unimplemented): second-factor enrollments.
table AuthFactors {
  id        uuid  pk  default(gen_random_uuid())
  user_id   uuid      filter   "Core Users row; plain uuid, no FK, same reason as above"
  type      enum(totp,webauthn,backup)  filter   "backup rows are pointers; codes live in AuthRecoveryCodes"
  handle    text      ?                   "TOTP secret ref / WebAuthn credential id (public part only)"
  enabled   bool      default(false) filter      "Enroll-then-confirm: rows arm only after the first successful verify"

  @timestamps
}

# STUB (Phase 4, unimplemented): hashed single-use recovery codes.
table AuthRecoveryCodes {
  id         uuid  pk  default(gen_random_uuid())
  user_id    uuid      filter   "Core Users row; plain uuid, no FK"
  code_hash  text                "SHA-256 hex of the random code; shown once at generation"
  used       bool     default(false) filter

  @timestamps
}

# SCIM push provisioning (RFC 7643/7644): the groups an external IdP has
# pushed to us, and their current members. The IdP calls our /scim/v2
# endpoints; the auth plugin owns discovery (these fragment tables and the
# auth.scim.request handler). Mapping an external group to an omni group
# and role is authorization and lives in the core GroupMappings table,
# which administrators edit. SCIM group ids are this table's ids; SCIM
# user ids are core Users ids; a SCIM user's externalId is written to
# OAuthIdentities as (provider = connection, subject = externalId).
table AuthExternalGroups {
  id            uuid         pk  default(gen_random_uuid())
  connection    text             filter   "SCIM connection name; matches the scim:<name> service account"
  external_id   text             filter   "IdP-side group id (what the IdP puts in the SCIM path)"
  display_name  text                        "IdP-side display name at last push (informational)"
  member_count  int              default(0)   "Cached member count at last push (informational)"
  last_seen_at  timestamptz                 "When the IdP last pushed this group"

  @timestamps
  @unique(connection, external_id)
}

table AuthExternalGroupMembers {
  id                uuid  pk  default(gen_random_uuid())
  connection        text      filter   "SCIM connection name (denormalised so a connection's rows sweep without a join)"
  external_group_id uuid      filter   "AuthExternalGroups row; plain uuid, no FK, per the fragment rule"
  user_id           uuid      filter   "Core Users row; plain uuid, no FK — the plugin links but never owns user semantics"

  @timestamps
  @unique(external_group_id, user_id)
}
