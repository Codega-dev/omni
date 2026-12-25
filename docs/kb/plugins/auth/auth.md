# plugins / auth

Part of [plugin context pages](../index.md). The plugin owns
*issuance*: every way a bearer comes into existence except the operator
token. The server keeps validating (HMAC `Issuer` secret,
`Authenticator`, state-cookie/CSRF, redirect allow-list, minting) and
owns the core identity tables (`Users`, `ApiKeys`, `OAuthIdentities`,
`SignupRules`, `Memberships`); the plugin resolves verified external
identities to core `Users` rows through the GraphQL API — exactly like
any other client — and never signs anything, never touches Postgres
directly, and never stores a password in the core schema. It registers
`ModeExclusive`: exactly one owner of identity resolution, so two
resolvers can never race `findOrLink` into duplicate users.

## Drivers

One closed `ConnectionType` enum — the login page, the
`OAuthIdentities.provider` column, and the audit trail agree on names:

- `oidc` (implemented) — generic OIDC: Google, Entra, Keycloak, Vault via
  `AUTH_OIDC_PROVIDERS [{name, issuer_url, client_id, ...}]`.
  `link_by_email` (default off) lets that IdP claim an existing account by
  email on first sign-in; turn it on only for an IdP authoritative for the
  addresses it asserts. Plugin accounts and root-group members are never
  linked by email, from any provider. Per-connection settings (all optional,
  all defaulted when absent):
  | Key | Meaning | Default |
  |---|---|---|
  | `scopes` | OAuth scopes to request | `["openid","email","profile"]` (an explicitly empty list is a configuration fault) |
  | `email_claim` | ID-token claim carrying the address | `"email"` |
  | `email_verified` | `"claim"` (the token's `email_verified` must be true) or `"trusted"` (the operator vouches the provider only asserts verified addresses; for providers with no such claim — Vault is the known case) | `"claim"` (anything else is a configuration fault) |
  | `subject_claim` | ID-token claim carrying the stable subject | `"sub"` (`"oid"` for Entra so the stored subject later matches a SCIM `externalId`) |
  | `display_name` | Login-button label | the connection name |
  | `link_by_email` | Claim an existing account by email on first sign-in | off |
  Vault example: `scopes ["openid","omni"]`, `email_verified "trusted"` —
  the operator defines a Vault scope templating `email` from entity
  metadata, since Vault issues no `email_verified` claim.
  Discovery once
  per provider at startup (`coreos/go-oidc`, the same library
  `internal/auth/oidc.go` uses); per-driver fault isolation, so one down
  IdP never darkens the others. Secrets arrive as
  `AUTH_OIDC_<NAME>_SECRET` via the secrets file, never the ini.
- `email` (implemented) — passwordless OTP via the comms plugin
  (`comms.send`). Numeric 6–8 digit codes, SHA-256 at rest, single-use,
  10-minute TTL (configurable, rendered into the message), 1–10 attempt
  cap, 60-second resend throttle, and a per-address budget (see below).
  No SMTP in this plugin — exactly one mail path to operate. A code proves an
  address and gives no name: an operator sets `Users.name` for these people.
- `ad` (Phase-4 stub) — Active Directory: LDAP bind now, Kerberos SSO
  later, **inside the same driver**. Join on `objectGUID`, LDAPS/StartTLS
  only, no NTLM ever. There will be no generic-LDAP driver.
- `local` (Phase-4 stub, default OFF) — quarantined Argon2id hashes in
  `AuthCredentials`, never `Users.password`. Promotion needs explicit
  operator opt-in.
- `totp` / `webauthn` / `backup-codes` (Phase-4 stubs) — second
  factors. First factor yields a 5-minute pre-auth token scoped to
  `auth.second.*`; only the second factor exchanges it for a session.
- `saml` (reserved stub) — built only on enterprise demand; offer OIDC
  first. No SMS driver will exist (email OTP + TOTP cover it).

## Handlers

- `auth.describe {}` — `{ connections: [...] }`, sorted by name;
  each entry carries `display_name` (login-button label) and `login`
  (`"oidc"` | `"email"` | `"none"` for stubs); stubs report
  `enabled: false` with the reason.
- `auth.resolve { provider, subject, email, verified }` — the shared
  issuance gate: link → same-email link → gated auto-create (deny
  overrides across the group `ltree`, same contract as the server's
  `findOrLink`). Answers `{ user_id, kind }`. Never mints.
- `auth.oidc.begin { connection, state, verifier, redirect_url, fresh? }` —
  answers `{ url }`, the provider's consent URL for the server's thin
  `/auth` router to redirect to. The redirect URL is the server's own
  callback (it owns `OAUTH_REDIRECT_BASE`); the plugin never derives it.
  `fresh: true` (signing) adds `prompt=login` and `max_age=0`.
- `auth.oidc.complete { connection, code, verifier, redirect_url }` —
  answers `{ provider, subject, email, verified, link_by_email,
  auth_time?, name?, given_name?, family_name? }`: a
  verified identity, never a user. The names are the token's claims as the
  provider wrote them, left out when they are missing or not text; the server
  cleans them and fills in an empty
  [account name](../../auth-and-identity.md#the-accounts-name). A verification failure is an error,
  never a partial identity. `auth_time` is the verified ID token's claim,
  left out when the provider omits it; sign-in ignores it. Resolution
  (`auth.resolve`) and minting stay server-side.
- `auth.email.start { email }` / `auth.email.complete { email, code }`
  — challenge lifecycle; complete answers `{ user_id, kind }`.
  Malformed input fails 1:1 (never a 500 for a caller error).
- `auth.email.sign.start { email }` / `auth.email.sign.complete { email,
  code }` — the same challenge store under the purpose `sign`, for a person
  already signed in. The server supplies the account's own stored address;
  complete answers `{ email, purpose: "sign" }` and resolves no user, so it
  never links or creates one.
- `auth.scim.request { connection, method, path, query, content_type,
  if_match, body }` — SCIM 2.0 push provisioning (RFC 7643/7644),
  dispatched by the server's `/scim/v2` route with the server's own
  identity after it authenticates the connection's bearer. Answers
  `{ status, etag, body }`; malformed IdP input is an in-envelope
  Error resource (400/404/409/412), never a Go error. `/Users`
  supports filter (`userName eq`, `externalId eq`), paging, POST,
  and `/{id}` GET/PUT/PATCH/DELETE; `/Groups` supports filter
  (`displayName eq`), paging, POST, and `/{id}` GET/PUT/PATCH/DELETE
  with `add`/`remove`/`replace` on `members`. A SCIM user's id is the
  core `Users.id`, its `externalId` links as
  `(provider = connection, subject = externalId)`, and DELETE
  deactivates instead of destroying.
- `auth.{ad,local,totp,webauthn,saml}.*` — registered refusals so the
  names are taken and the error is explicit, not a 503.

## The server seam

The server is a thin router: the auth plugin owns every identity
connection (which connections exist, how an identity is verified, whether
a provider may claim an account by email); the server owns the
browser-flow mechanics it already owns (state cookie, PKCE verifier,
redirect allow-list) plus minting and auditing; authorization stays in
omni (groups, roles, memberships).

`GET /auth/connections` (unauthenticated, per-client rate-limited)
answers `{ connections: [...] }` from `auth.describe`, filtered to
enabled; with no plugin connected it lists the legacy env providers.
`GET /auth/{provider}/login` seals state + PKCE exactly as before and —
when the name is a plugin connection — dispatches `auth.oidc.begin` and
redirects to the returned URL. `GET /auth/{provider}/callback` verifies
the cookie exactly as before, dispatches `auth.oidc.complete`, then runs
the existing `auth.resolve` → mint → audit path unchanged. A legacy env
provider keeps working only while the plugin has no connection of that
name; a plugin connection wins on collision. The handler never caches
the connection list beyond the request (the plugin can be approved or
restart at any time). Boot logs one deprecation warning naming this
runbook whenever env providers are configured.

`POST /auth/email/start|complete` (unauthenticated like the OIDC
pair) dispatch to the plugin and mint server-side with the same
credential shapes and audit events as the callback, so the trail cannot
tell which driver issued. The OIDC callback resolves through
`auth.resolve` when the plugin is connected and falls back to local
`findOrLink` only when no plugin serves it (`resolveIdentity` in
`cmd/omni/oidc.go`): the local fallback keeps explicitly linked accounts
working before the plugin is installed and while it restarts, but it
never links by email — that is a plugin decision (`link_by_email` per
connection) only. A connected plugin's answer is final. A refusal
carries the `NOT_ALLOWED` code and becomes a 403, and any other error
fails the login rather than asking a second resolver. Email-budget
refusals carry `RATE_LIMITED` and become a 429. State cookies, PKCE,
redirect policy, and the HMAC secret never leave the server.

`POST /auth/sign/email/start|complete` and `POST /auth/sign/oidc/start` run
the fresh sign-in behind a signing proof (see [Auth & identity](../../auth-and-identity.md)
"Fresh sign-in: the signing proof"). An auth plugin older than this feature
cannot produce one. It has no `auth.email.sign.*` handlers, so the server
answers `SIGNING_UNAVAILABLE` and sends no code. It ignores `fresh`, so its
URL lacks `prompt=login` and the server refuses before redirecting; it also
reports no `auth_time`, which the callback requires.

- **invariant:** a code verifies only for the purpose it was issued for. A
  login code never proves a signature, and a signing code never signs
  anyone in.

`auth.resolve` and `auth.email.*` answer only the server: the server's
plugin proxy refuses `auth.*` to clients (404), and the handlers
themselves require the server's own dispatch identity
(`plugin.RequireServer`). `auth.resolve` also refuses the `email`
provider, since an email identity is proven only by a code.

Brute-force budget per address, shared by login and signing codes, enforced in `challengeStore`
(`plugins/auth/email.go`) and not operator-tunable:

| Bound | Value |
|---|---|
| Wrong codes per code | `AUTH_OTP_MAX_ATTEMPTS` (default 5) |
| Gap between codes | 60 s, measured from the last code issued |
| Codes per address | 3 per rolling hour |
| Wrong codes per address | 15 per rolling 24 h, then the address is locked |

A locked address gets no new codes and fails every verify, even with the
right code, until its oldest failure ages out. Exhausting, expiring, or
replacing a code never resets any of these: the history outlives the
challenge. At most 15 guesses a day against a 6-digit code puts the
expected time to guess one at about 90 years. Budgets are in-memory, so
a plugin restart clears them.

The server adds a per-client limit on both routes (`authIPRateLimit` in
`cmd/omni/authratelimit.go`): 10 requests back to back, then 10 a
minute, keyed by IPv4 address or IPv6 /64, answering 429 with
`Retry-After`. It caps how fast one client can spray codes across many
addresses and how many emails it can trigger, and it survives plugin
restarts. SSO logins are unchanged (IdP-side throttling).

## Configuration

`OMNI_ENDPOINT` (default `http://localhost:8080/query`),
`AUTH_DRIVERS` (default `oidc,email` — stub families refuse regardless),
`AUTH_OIDC_PROVIDERS` (JSON array, empty = OIDC reports
needs-configuration, never fatal; per-entry `link_by_email`, `scopes`,
`email_claim`, `email_verified`, `subject_claim`, `display_name` — see
Drivers above), `AUTH_OTP_TTL` (max 30m),
`AUTH_OTP_LENGTH` (6–8), `AUTH_OTP_MAX_ATTEMPTS` (1–10),
`AUTH_AD_URL/BASE_DN/BIND_DN` (declared for status display; starts
refuse). Secrets (`AUTH_OIDC_<NAME>_SECRET`, `AUTH_AD_BIND_PASSWORD`) live in
`/etc/omni/auth-plugin.secrets`, never the ini or the environment; `declareConfig` never persists them.

## Vocabulary proposal

`auth.dsl` (`AuthConnections` / `AuthChallenges` / stub
`AuthCredentials` / `AuthFactors` / `AuthRecoveryCodes`, plus the SCIM
`AuthExternalGroups` / `AuthExternalGroupMembers` discovery tables) is
announced at registration and recorded as a proposal; an operator
approves it via `/schema/apply` with `"auth"` as the fragment. Until
then the server reports `needs-schema`. Cross-table links are plain
uuids with no FKs on purpose: the plugin links to users but must never
constrain their lifecycle. v1 challenge state is in-process (codes live
≤ 10 minutes); the `AuthChallenges` table is the declared durability
follow-up.

## SCIM mapping and origin semantics

Discovery is the plugin's; mapping is authorization and lives in the
core `GroupMappings` table, which administrators edit with
`omni group-mapping add --connection <c> --external <id>
[--name <display>] --group <path> --role <name>` (`list
[--connection]`, `rm <id>`). After any `/Groups` change, and in a
sweep at startup and every 10 minutes, the plugin ensures a
`Memberships` row `(user, group, role, origin = "connection:<name>")`
for every implied member and deletes managed rows no mapping implies
anymore. Rows with a null origin (a person granted it — UI,
AccessRequest, CLI) or another connection's origin are never touched:
the sync removes only what it created. Removing a user from every
group leaves the account alone — deactivation is only ever
`active: false`.

Vault and Keycloak have no SCIM client; map their groups by hand with
`omni group-mapping add`.

## Cutover runbook (Google → plugin)

1. Install + approve the plugin; confirm `auth.describe` lists the
   connections and the row is `approved`. The server's `GET
   /auth/connections` now lists the plugin's enabled connections, and a
   plugin connection wins on name collision — the env provider stops
   serving `google` the moment the plugin lists it.
2. Set `AUTH_OIDC_PROVIDERS` with the existing Google client id
   (`link_by_email: true` so the first sighting claims the existing
   account by email); `AUTH_OIDC_GOOGLE_SECRET` via the secrets file.
   Restart.
3. Sign in: `(google, sub)` links to the existing `Users` row via
   same-email linking on first sight — no duplicates. Verify the audit
   `login` event names `sso login via google` either way.
4. Only then retire `GOOGLE_OAUTH_CLIENT_ID/SECRET` from the server
   env. The fallback covers any gap: with the plugin down, explicitly
   linked accounts still resolve locally — but nothing links by email
   locally, so first sightings during an outage fail closed (403)
   instead of creating duplicates.

## Permissions manifest

What this plugin may touch is declared in
[`plugins/auth/permissions.txt`](../../../../plugins/auth/permissions.txt):
one `<action> <resource>` grant per line, announced at registration and
materialised when an operator approves the AccessRequests ticket the
server files for the plugin. See [Plugins](../../plugins.md)
"Permissions".

## See also

- [Identity sources](identity-sources.md) — connection versus driver,
  the connection settings, Vault end to end, secrets through Vault
  Agent.
- [Plugins](../../plugins.md) — the plugin model, auth, and the request envelope.
- [Plugin-owned schema](../../plugin-schema.md) — fragments and the proposal flow.
- [Auth & identity](../../auth-and-identity.md) — validation, JWTs, OIDC SSO.
- [Permissions & scoping](../../permissions-and-scoping.md) — what the resolved identity authorizes.
- [Configuration](../../configuration.md) — environment and ini configuration.

## Requirements

```omni-table
query: table
table: requirements
columns: [title, origin, coverageState]
hierarchy: parentId
insertDefaults: {"component": "plugins/auth"}
filter: {"component": {"_in": ["plugins", "plugins/auth"]}}
```
