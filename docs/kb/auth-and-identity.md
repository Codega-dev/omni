# Auth & identity

omni authenticates every request to its data plane and resolves it to a
principal — a `User` — that the rest of the server reasons about. It does **not**
store passwords. Identity comes from three credential shapes that all arrive the
same way (a bearer token) and from OIDC providers that own the actual
authentication.

## The no-password principle

There is no email-and-password table and there never will be. Credential handling
is delegated to identity providers that specialize in it — OIDC (SSO) for humans,
minted API keys for machines and desktop sessions, and signed JWTs for web
sessions. (The `Users` table carries a legacy `password` column marked `hidden`,
never exposed in GraphQL and not part of any login path; omni's auth code never
reads it.) See [Philosophy](philosophy.md) → *delegate auth; never store
passwords*.

## The bearer token, and the middleware

Every authenticated endpoint sits behind one `Authenticator` middleware
(`internal/auth/middleware.go`). It pulls the credential from the
`Authorization: Bearer <token>` header via `bearerToken` (case-insensitive
prefix, trimmed) and **401s any request with no bearer token** — there is no
anonymous fallthrough. Its invariant: *the next handler runs only for a request
whose credential verified; every other request gets 401.*

`authenticate` dispatches on the token's shape, in this order:

1. **JWT.** A token with exactly two dots is verified as a JWT.
2. **API key.** Anything else is looked up as an API key: unknown keys get
   **401**, the same as a missing bearer — there is no credential that
   authenticates without a user behind it.

The resolved `User` (`ID`, `PermissionVersion`, `Kind` of `human`/`plugin`/
`service`) is attached to the request context and read downstream by the
permission engine, the scoping hooks, owner auto-fill, and the plugin shim.

### JWTs — the Issuer

A single `Issuer` (`internal/auth/jwt.go`) signs and verifies the server's JWTs
with a shared HMAC secret, minting tokens with a **15-minute TTL**
(`cmd/omni/main.go`). Claims carry the subject (user ID), issued/expiry times, the
user's `permission_version` (`pv`), and `kind`. Verification **rejects any
non-HMAC algorithm**, defeating the classic `alg`-confusion attack, and rejects
expired tokens.

Tokens are issued only to **human** accounts, and verification rejects a token
of any other `kind`: plugins authenticate with keys, and a plugin-kind token would
bypass role checks.

JWTs are tied to permission state: sign-in embeds the account's current
`permission_version`, and the middleware compares it with the stored value on every
request (`versionLookup` in `cmd/omni/revocation.go`), rejecting a stale token. A
database trigger (`omni_grant_version`, installed at boot once the column exists)
bumps the version for everyone a `Memberships`, `GroupRoles`, or
`RolePermissions` change affects, and for the members of a re-parented or deleted
group, so a session ends the moment its grants change and the client signs in
again. An account with `disabled` set authenticates nowhere: no sign-in, no
session, no API key.

### Self-service revocation

A signed-in person manages their own credentials (`cmd/omni/revocation.go`):

- `GET /auth/keys` lists their API keys (never the keys themselves): name, when each was
  made, last used and expires, its `limits`, and `current` on the key the request came with.
- `POST /auth/keys` makes one for a program ([limited keys](#limited-keys)).
- `DELETE /auth/keys/{id}` revokes one of their own keys; another person's key
  answers 404.
- `POST /auth/signout-everywhere` bumps their `permission_version`, ending every
  session, deletes all their API keys and revokes their OAuth grants.
- `GET /oauth/grants` and `DELETE /oauth/grants/{id}` list and revoke the AI clients signed in as
  them ([OAuth for AI clients](#oauth-for-ai-clients)).

Each records an audit event. Disabling an account is an operator action through the `Users`
table, and so is revoking someone else's key, through `ApiKeys` or the page below.

The server serves a page for this, `access_tokens` ([views](plugins/views.md#the-servers-own-pages)),
which any client that reads served pages can show: a person's keys, one to be made, and their
connected applications. An operator sees everybody's keys below their own.

### Limited keys

A person can give a program a key that does less than they may:

```http
POST /auth/keys
{"name": "Reports script", "expires_in_days": 90,
 "roles": ["wiki/wiki_reader", "search/search_user"], "groups": ["<group id>"]}
```

The answer has the key in `key`, once. `roles` are role templates, `<plugin>/<role>` as
in `GroupRoles.template`; the key may do what one of them allows. `groups` is optional and
holds the key to those groups and the ones beneath them; the person has to be a member there.
A key lives 90 days unless `expires_in_days` says otherwise, 365 at most. A key made here
always has roles; one that may do all its owner may comes from signing in or `omni apikey`.

The limit is a ceiling (`ApiKeys.limits`, `auth.Limit`), never a grant. The person's own
roles are resolved on every request as always, and the request has to be inside both, so
the key loses what they lose and gains nothing when they are promoted. A change to a role
template reaches the keys too. The template tag decides and not the role's name, because
only the server writes it. Conditional permissions of a template allow a key nothing.

**Where it works.** `/query`, `/subscriptions`, `/files/`, `/plugin/` and `/mcp`, where the
permission engine decides (`Authenticator.MiddlewareFor`). Every other route answers 401:
a limited key makes no keys, signs nobody out, signs no page and never passes the operator
gate, whoever owns it. A delegated token minted from it carries the limit, so a plugin that
acts for its caller is held to it as well; that token outlives a revoked key by up to an hour,
as it does for any key.

`last_used` on a key is up to ten minutes behind.

### API keys

An API key is a 256-bit random token (`internal/auth/apikey.go`). Only its
**SHA-256 hash** is ever persisted (in the `ApiKeys` table); the raw key is shown
to the caller exactly once. A fast hash is correct here precisely because the key
is high-entropy — there's nothing to brute-force, and a presented key resolves to
its row with one indexed lookup on `key_hash`. Keys can carry an `expires_at`.
(Passwords, being low-entropy, would need bcrypt — but omni stores none.)

API keys are provisioned two ways: the **`omni apikey` CLI** subcommand for
operators, and the **OIDC desktop flow** below, which mints a 90-day per-user key
so a native client survives past the 15-minute JWT TTL with no refresh dance.

## OIDC SSO

Browser SSO (`cmd/omni/oidc.go`, `cmd/omni/authconnections.go`) is a thin
router mounted whenever `OAUTH_REDIRECT_BASE` is set — even with no legacy
env provider, so plugin-only connections work. **The auth plugin owns
authentication** (which connections exist, how an identity is verified,
whether a provider may claim an account by email); **the server owns the
browser-flow mechanics** (state cookie, PKCE verifier, redirect
allow-list) plus minting and auditing; authorization stays in omni.
Three endpoints, sitting outside the auth middleware (they *are* the
login path):

- **`GET /auth/connections`** — the login page's connection list:
  `{ connections: [{ name, type, display_name, login }] }`, from the
  plugin's `auth.describe` filtered to enabled; with no plugin connected
  it lists the legacy env providers. Unauthenticated. Deliberately
  uncached beyond the request: the plugin can be approved or restart at
  any time.
- **`GET /auth/{provider}/login`** — starts the OAuth2 authorization-code flow.
  It seals the CSRF state, PKCE verifier, post-login redirect, and requested
  token type into an HMAC-signed, `HttpOnly`, single-use cookie scoped to
  `/auth/`, then — when the name is a plugin connection — dispatches
  `auth.oidc.begin` and redirects to the returned consent URL (a plugin
  connection wins on collision); otherwise the legacy env table serves it.
- **`GET /auth/{provider}/callback`** — completes it. It verifies the state cookie
  (constant-time), then — for a plugin connection — dispatches
  `auth.oidc.complete` (a bad cookie never dispatches) and otherwise
  exchanges the code with the legacy provider; **requires a verified
  email**, resolves the identity to a `Users` row, and mints a
  credential. The handler's invariant: *a JWT is issued only after the callback
  verifies the state cookie (CSRF) and the provider verifies the identity.*

Legacy env providers (`GOOGLE_OAUTH_CLIENT_ID` / `_SECRET` +
`OAUTH_REDIRECT_BASE`) are **deprecated**: move each connection into the
auth plugin (see [the cutover runbook](plugins/auth/auth.md)). Boot logs
one warning naming that runbook whenever env providers are configured.

The callback mints either a **session JWT** (the web path, default) or a
**long-lived API key** (the `token_type=apikey` desktop path — honored from the
*sealed cookie*, not a spoofable callback query arg). The credential is returned
via an allow-listed redirect (loopback always permitted, per RFC 8252; any other
target must match an `OAUTH_ALLOWED_REDIRECTS` prefix — an open redirect would leak
the token) or rendered on a copy-paste page.

### OAuthIdentities — link, then gated auto-create

The local fallback `findOrLink` (plugin absent) resolves a verified OIDC
identity to a user in two steps, recording the link in the
**`OAuthIdentities`** table (keyed by the stable `(provider,
subject)` pair — the OIDC `sub`, never the email). The plugin's
`auth.resolve` applies the same first and third steps plus a second one
it alone owns:

1. **Already linked** — an existing `(provider, subject)` row → that user.
2. **Link to existing** — *plugin only*: a `Users` row with the same email
   → link the identity on first sign-in, then return that user — and only
   when that connection sets `link_by_email` (an IdP authoritative for the
   addresses it asserts), never for plugin accounts or root-group members.
   The local fallback never links by email.
3. **Gated auto-create** — no user yet → consult the **`SignupRules`** table. Rules
   are matched on the email's domain, one exact address (a `domain` value
   containing `@`), or `*`, and resolved with **deny-overrides
   across the group hierarchy**: an `allow` at a group survives only if no `deny`
   sits at that group or any ancestor (and no global deny exists) — deny wins
   in every combination of address and domain rules. If signup is
   admitted, a new `human` user is created, the identity linked, and the user
   **enrolled** into the groups/roles the surviving allow rules name (via
   `Memberships`). Otherwise the callback answers **403**, never 500. Manage
   the table with `omni signup-rule add --domain <domain> | --email <address>`:
   exactly one of the two flags, `--domain` refuses a value containing `@`,
   and `--email` stores the address normalised (lowercased, trimmed).

This is the only place omni creates user rows, and it does so only when the
database signup policy explicitly admits the email — closed by default.

### The account's name

`Users.name` is what others see, and what a signature is printed with. A sign-in through
an identity provider fills it in when it is empty, for a new account and an old one alike
(`fillEmptyName` in `cmd/omni/signinname.go`).

- **Where it comes from.** The `name` claim of the ID token, or `given_name` and
  `family_name` when `name` says nothing. The provider sends them for the `profile`
  scope, which a connection asks for by default.
- **What is taken.** One line of at most 100 characters. White space is collapsed;
  controls, bidirectional overrides and invisible characters are dropped. A value that
  is blank or only an email address is no name (`auth.ProfileNames.Display`).
- **invariant:** a name that is there is never changed, whoever set it. The test is part
  of the write, so a name an operator gives at the same moment stays.
- **invariant:** only a sign-in that succeeded names an account: the token has passed
  every check, and the account is a person's and not disabled. A fresh sign-in for
  signing names nobody.
- **The trail** has it as an `update` of the user, source `auth`, with the name and the
  provider it came from.
- **An email code gives no name.** Nor does a provider without the claim. An operator
  sets it: `mutation { updateUsers(id: …, input: {name: "…"}) { id } }`.
- **People cannot change their own.** Writing `Users` takes a grant in the root group. A
  provider may let people edit their name there, so the first one it sends is as
  reliable as the provider; correct it with the same mutation.

**SignupRules enroll at signup; AccessRequests afterwards.** After the
callback enrolls a new user, later access changes never come from another
rule evaluation — they come from **AccessRequests** tickets: the user (or
anyone) requests a role, and an admin approves it as a membership, folds
grants into an existing role, or mints an exception role. Roles stay the
only grant unit either way. See [Tickets](tickets.md) and
[Permissions & scoping](permissions-and-scoping.md).

## OAuth for AI clients

An AI client (Claude Code, Claude Desktop, a claude.ai connector) signs in **as the person** and
presents a bearer token on `POST /mcp`; omni is the OAuth 2.1 authorization server for that one
endpoint. It reuses everything above — the login (SSO or email), the `Issuer`, the bearer
middleware and revocation — and adds issuance (`cmd/omni/oauth*.go`). It is mounted whenever
`OAUTH_REDIRECT_BASE` (the public origin) is set and sign-in (the OIDC handler) is available;
without sign-in it is neither mounted nor advertised. Protocols: MCP Authorization (2025-06-18),
RFC 9728, RFC 8414, RFC 7591, PKCE (RFC 7636, S256 only), RFC 8707, RFC 8252.

**Discovery.** Both documents are unauthenticated and derive from the public origin.
`GET /.well-known/oauth-protected-resource` names the resource (`<origin>/mcp`), the
authorization server (`<origin>`) and `bearer_methods_supported: ["header"]`.
`GET /.well-known/oauth-authorization-server` names the endpoints below, `response_types: code`,
grants `authorization_code` and `refresh_token`, `code_challenge_methods_supported: ["S256"]` and
`token_endpoint_auth_methods_supported: ["none"]`. An unauthenticated `POST /mcp` answers 401
with `WWW-Authenticate: Bearer resource_metadata="<origin>/.well-known/oauth-protected-resource"`,
so a client finds its way with no configuration.

**Registration.** `POST /oauth/register` (RFC 7591; unauthenticated, behind the auth IP limiter)
takes `client_name`, `redirect_uris`, `token_endpoint_auth_method: "none"`. It refuses confidential
clients, a missing name, and any redirect that is not `https://…` or loopback `http://` (`127.0.0.1`,
`localhost`, `[::1]`), with `invalid_client_metadata` / `invalid_redirect_uri` bodies. It stores an
`OAuthClients` row and returns the `client_id`. Registration is public by design; what a client may
do is decided at authorize time by the person who signs in.

**Authorize and consent.** `GET /oauth/authorize` validates the client, the registered
`redirect_uri` (a loopback redirect matches on any port, RFC 8252), `response_type=code`,
`code_challenge` with `code_challenge_method=S256`, `state`, and `resource` (must equal
`<origin>/mcp`). An unknown client or unregistered redirect gets an error page, never a redirect;
any other fault redirects to the client with an RFC 6749 error — all before anyone signs in. A
valid request is sealed into an HMAC'd, HttpOnly cookie (the same mechanism as the SSO state
cookie) and the browser goes to sign in: straight to `/auth/{provider}/login` when one SSO
connection is enabled, otherwise a chooser page listing the connections (and an email form when
email sign-in is on). Sign-in returns to `/oauth/continue` with the session JWT in a short-lived
`/oauth/`-scoped HttpOnly cookie — never in a URL. The flow's cookies are `Secure` only when the
public origin is `https://`, so a development server on `http://localhost` can finish a sign-in.
`/oauth/continue` shows the consent page ("Allow
<client> to act as <email> on omni?"); the form carries a nonce from the sealed request. Allow mints
a random code, stores only its hash in a new `OAuthGrants` row with the challenge, redirect and
resource and a 5-minute expiry, and redirects to `redirect_uri?code=…&state=…`; decline redirects
with `error=access_denied`.

**Tokens.** `POST /oauth/token` (form-encoded):

- `grant_type=authorization_code` checks the code hash, the PKCE verifier against the stored
  challenge, `redirect_uri` and `client_id`, and that the code is unexpired and unused. A reused code
  fails **and revokes the grant** (RFC 6749 §4.1.2). It returns `access_token`, `refresh_token`,
  `expires_in: 3600`.
- The access token is a JWT from the same `Issuer` with the person's `sub`, `pv` and `kind`, plus
  `client` (the client's registered name) and `aud` (`<origin>/mcp`). The bearer middleware verifies
  it exactly as it verifies a session JWT, so it is bound to `permission_version`: a grant change or
  sign-out ends it. `auth.User.Client` carries the `client` claim, empty for every other credential.
- The refresh token is random and stored only as a hash on the grant. `grant_type=refresh_token`
  rotates it: the old hash stops working at once. The grant expires 90 days after its last refresh
  (like the desktop API key), and a disabled account refuses refresh.

**An OAuth token works only where its audience is accepted.** For an ordinary client that is `/mcp`
and nowhere else; for an app client it is the app host's API surface — `/query`, `/subscriptions`
and `/files/`, mounted through `MiddlewareOnly(<app origin>)` (see [Web apps](web-apps.md)). The
consent page tells the person what the client may act on, and RFC 8707 resource indicators exist so
that is true. A JWT whose `aud`
is non-empty is valid only where the request accepts exactly that audience. `Verify` fills
`auth.User.Audience` from the claim; `authenticate` refuses a mismatch with a 401
(`errWrongAudience`). The accepted audience rides in the request context
(`auth.WithAcceptedAudience`), and `/mcp` mounts through
`Authenticator.MiddlewareFor(<origin>/mcp)`; an app host's `/query`, `/subscriptions` and `/files/`
mount through `MiddlewareOnly(<app origin>)`, the only other place an audience token is accepted. The other audience is `urn:omni:delegated`
(`auth.DelegatedAudience`), which `/query`, `/files/` and `/plugin/` accept through
`MiddlewareFor(auth.DelegatedAudience)` (see [Delegated tokens](#delegated-tokens-a-plugin-acting-for-its-caller)).
Every other route on the main host stays on `Middleware`, which accepts no audience, so `/query`, `/plugin/`,
`/schema/*`, the websocket, `/oauth/grants` and the self-service routes refuse an OAuth access
token, and a new route is closed by default. The
context carrier matters: the MCP schema tools authenticate a second time through the schema
gate with the context of the `/mcp` request, so `schema_plan` and `schema_apply` accept the
token there and nowhere else. A session JWT (no audience) and an API key behave as before on every
route; with no public origin configured no audience token exists. The comparison is exact.

**Attribution.** A tool call under an OAuth token writes its audit rows with `source = mcp` and
`message` `client: <name>` from the claim. The self-declared MCP session name is only the fallback
for API-key callers ([MCP](mcp.md)).

**Revocation.** `GET /oauth/grants` lists the caller's own grants (client, created, last refresh);
`DELETE /oauth/grants/{id}` revokes one of their own and answers 404 for anyone else's;
`POST /auth/signout-everywhere` also revokes every grant. A revoked grant refuses refresh; the live
access token dies at its one-hour expiry or at the next `permission_version` bump, whichever is
first. Row visibility for these tables follows the identity-tables rule: `OAuthClients` is
visible to root readers only, and an `OAuthGrants` (or `OAuthIdentities` / `ApiKeys`) row is
visible only to its own `user_id`. A grant held in the root group lists every row; a grant
held in a group lists only the caller's own. See [Permissions & scoping](permissions-and-scoping.md#identity-tables).

**Out of scope.** Scopes (the person's permissions are the scope), confidential clients, the device
code flow, a third-party authorization server, and any change to how plugins or CLIs authenticate.

## Provisioning (SCIM push)

Some directories never take part in a login: the identity provider
pushes its users and groups to omni over **SCIM 2.0** (RFC 7643 schema,
RFC 7644 protocol), and omni never holds a credential for their
directory — there is no pull, no LDAP bind, no stored directory secret.
The IdP's duty is to notify us; ours is to recognise its token.

Operator steps, per connection (say `entra`):

1. Apply the core schema change on an existing database (the
   `GroupMappings` table and `Memberships.origin` ride the normal
   schema migration), and approve the auth fragment again — it now
   declares the `AuthExternalGroups` / `AuthExternalGroupMembers`
   discovery tables.
2. Mint one token per connection: `omni scim-token --connection entra`
   (again after compromise, with `--rotate`). It prints the key once;
   only the hash is stored. Each connection gets its own service
   account (`scim:entra@localhost`), its own grant-less role, and its
   own membership — one connection can never push another's users.
3. Paste the base URL into the IdP: `https://<host>/scim/v2`, with the
   token as the Bearer. Entra, Okta, OneLogin, JumpCloud, and Google
   Workspace can push; Vault and Keycloak have no SCIM client — map
   their groups by hand instead (see below).

What the IdP sends: `POST/GET/PUT/PATCH/DELETE` on `/Users` and
`/Groups`, plus the static `/ServiceProviderConfig`, `/ResourceTypes`,
and `/Schemas`. A pushed user's `externalId` is stored as the
`(connection, subject)` link, so a later OIDC login with `subject_claim`
set to `oid` lands on the same row. `active: false` disables the
account; DELETE deactivates rather than destroying — data outlives the
IdP's view of it. What omni never does: pull the directory, store a
directory credential, or let one connection touch another connection's
rows (a non-`scim:` bearer on `/scim/v2` answers 403).

Entra note: set the connection's `subject_claim` to `oid` so the SCIM
`externalId` and OIDC logins meet on one row — Entra's `sub` is
pairwise per application and will not match.

Authorization half: discovering pushed users and groups is the auth
plugin's; mapping an external group to an omni group and role is
`omni group-mapping add --connection entra --external <id>
--group <path> --role <name>` (see `plugins/auth/auth.md`). Vault and
Keycloak groups are mapped the same way by hand.

## EnrichIdentity — what the server vouches for to plugins

When a request is proxied to a plugin (`/plugin/<handler>`), the server builds the
identity envelope **only** from the authenticated session — never from the request
body — so a client cannot spoof who it is (`internal/engine/plugin_http.go`). The
base envelope carries `UserID` + `Kind`; `EnrichIdentity` (wired in
`cmd/omni/main.go`) fills in the **email** and the caller's **group memberships**
by DB lookup. These are the facts the server *vouches for*; the plugin reads them
from the envelope and trusts them. The envelope carries the **Direct**
memberships; a plugin that needs the subtree expands it itself (see the
Direct-versus-Visible split in [Permissions &
scoping](permissions-and-scoping.md)). An enrichment error is non-fatal — the base
identity is forwarded.

## Delegated tokens: a plugin acting for its caller

A plugin's key is a `kind = plugin` principal: it sees every group and holds the plugin's
grants. Without help, a handler that writes to omni on a caller's behalf lends the caller the
plugin's access. So for each relayed call from a person (`/plugin/<handler>` and a plugin tool
on `/mcp` share the relay, `PluginHTTPHandler.Call`), omni mints a **delegated token** for the
caller and puts it in the request envelope (`RPCRequestPayload.CallerToken`). A handler that
opts in with `plugin.AsCaller(ctx)` calls omni as the caller; see [Plugins](plugins.md)
"Acting as the caller".

- **Who gets one.** A person or a service account: an authenticated `kind = human` or
  `kind = service` caller with an id. Never a plugin caller
  (`delegable` in `internal/engine/plugin_http.go`; `Issuer.IssueDelegated` refuses any other
  kind, as `Verify` does). A delegated token is the only token a service account ever holds:
  `Verify` refuses a `service` token with any other audience. A mint error relays the call
  without a token.
- **Its claims.** `sub` (the caller), `pv` (the caller's permission version, read from the
  database at mint time by `newDelegationMinter` in `cmd/omni/delegation.go`, because an
  API-key caller's credential carries none), `kind` (`human` or `service`), `aud = urn:omni:delegated`,
  and `act.sub`, the RFC 8693 actor claim naming the plugin identity the router picked.
  `Verify` refuses a delegated-audience token without `act` and an `act` claim on any other
  audience, and returns the actor in `auth.User.Actor`.
- **Its lifetime.** One hour (`auth.DelegatedTTL`), so a hand-off job that writes to omni
  near its end still can. Any grant change ends it earlier: the permission version is
  compared on every request, like a session token's.
- **Where it works.** `/query`, `/files/` and `/plugin/` mount through
  `MiddlewareFor(auth.DelegatedAudience)`: the data the caller could read and write, the
  files they could fetch, and other plugins they could invoke. Every other route refuses it
  with the wrong-audience 401, so a plugin holding one can never sign the person out
  everywhere, mint API keys (`/auth/keys`), touch the schema routes or open `/mcp`,
  enable a module for a group (`/plugins/enable`) or decide an access request
  (`/accessrequests/approve|deny`, `/plugins/permissions/decide`).
- **The trail.** A change made under it records the person as `actor_id` and the plugin as
  `via_id` (see [Audit trail](audit-trail.md)). Guards see the same plugin as `actor.agent`
  (see [Tickets](tickets.md#transitions)).

## Fresh sign-in: the signing proof

Some actions are recorded in a person's name, an approval signature for example, and a session
that has been open all day is not evidence that the person is at the keyboard. For those a client
asks the person to sign in again and gets a **signing proof**: a token saying that this account
signed in just now, good for one plugin call. The flow is `cmd/omni/signing.go`, the token
`internal/auth/signing.go`.

**Getting one.** The person must already be signed in, with a session JWT or with the API key a
desktop app holds. The key only starts the flow; completing the sign-in is what mints the proof.

By email code (works whatever the identity provider):

1. `POST /auth/sign/email/start`. omni reads the account's own stored address and the auth plugin
   mails a signing code to it. The request body is ignored, so no client can name an address.
2. `POST /auth/sign/email/complete {"code": "..."}` answers `{proof, expires_at, auth_method}`.

By an OIDC connection of the auth plugin:

1. `POST /auth/sign/oidc/start {"connection": "...", "redirect": "..."}` answers `{url}`.
   `redirect` follows the sign-in rules (loopback, or an `OAUTH_ALLOWED_REDIRECTS` entry) and has
   no fragment.
2. The client opens `url` in a browser within two minutes. omni seals the flow into the sign-in
   state cookie and redirects to the provider with `prompt=login` and `max_age=0`.
3. The provider returns to the connection's usual `/auth/{provider}/callback`. omni checks the
   state, the identity and the ID token's `auth_time`, and redirects to `redirect` with
   `signing_proof` or `signing_error`: in the query for a loopback address, in the fragment for any
   other and for a page of this server, like a sign-in token.

**Using one.** Send it in the `X-Omni-Signing-Proof` header of the `POST /plugin/<handler>` call,
beside the usual bearer. omni verifies it, uses it up, and tells the plugin when and how the person
signed in (`auth_time`, `auth_method` in the identity); see [Plugins](plugins.md) "Requiring a fresh
sign-in". It is a header because the body belongs to the plugin and is relayed untouched, so a proof
in the body would be handed to the plugin. A native client and a WASM client's `fetch` can both set
it. A call without the header works as before.

- **invariant:** a proof is minted only by completing a fresh authentication, and only for the
  account that started the flow. An identity that belongs to another account, or to none, is
  refused; the flow reads `OAuthIdentities` and never links or creates an account.
- **invariant:** a proof authenticates nothing. Its audience is `urn:omni:signing`, which `Verify`
  refuses whatever audience a route accepts, and a session, delegated, OAuth or API credential is
  never accepted as a proof.
- **invariant:** a proof works once, within five minutes of the sign-in (not of the mint). Of any
  number of simultaneous uses exactly one succeeds.
- **invariant:** `auth_time` and `auth_method` come only from a proof the server just used up. No
  body, header, MCP call or websocket message can set them, and without a proof they are empty.
- **invariant:** an OIDC proof needs a verified `auth_time` inside the last five minutes. The round
  trip alone proves nothing, because a provider may answer from an old session.
- **invariant:** a signing code and a login code are different codes: neither is accepted in place
  of the other. Both draw on the same budget per address.
- **invariant:** a proof that is bad, expired, used or somebody else's refuses the whole call. It
  never runs as if no proof had been sent.
- **invariant:** every mint, use and refusal is audited (`signing.proof.mint`, `signing.proof.use`)
  with the proof's id, never the proof or the code.

**Who can.** A person on their own session or API key. Plugins, service accounts, and delegated,
OAuth and app tokens can neither start the flow nor use a proof, so a plugin acting for a person
cannot sign as them. The proof carries the account's permission version, so signing out everywhere,
a grant change or disabling the account ends it.

**Single use across processes and restarts.** Using a proof inserts its id into `IdempotencyKeys`,
whose primary key lets one insert win however many server processes share the database. The row and
the signing key both live in the database, so a restart neither revives a used proof nor breaks an
unused one. If the row cannot be written the call is refused with a 503. Keep the rows for at least
a day when pruning the table. A flow still in progress does not survive a restart (the state cookie
is sealed with a per-process key, and the plugin keeps codes in memory), nor does an OIDC flow whose
steps reach different processes; the person starts again.

**Other transports.** The header is read only on `/plugin/`. `/mcp` refuses a request carrying it
with a 400, the websocket relays no client calls to plugins, and an app host has no `/plugin/`.

| Refusal code | Where | Meaning |
|---|---|---|
| `SIGNING_PROOF_INVALID`, `_EXPIRED`, `_USED`, `_FOREIGN` | `/plugin/`, 403 | Sign in again; the plugin was not called |
| `SIGNING_PROOF_UNAVAILABLE` | `/plugin/`, 503 | The proof could not be checked or recorded; retry |
| `SIGNING_NOT_ALLOWED` | `/auth/sign/` | Not a person on their own credential, or the account changed |
| `SIGNING_CODE_INVALID` | `/auth/sign/email/complete` | Wrong, expired or spent code |
| `RATE_LIMITED` | `/auth/sign/email/start`, 429 | The address has had its codes for now |
| `SIGNING_IDENTITY_MISMATCH` | redirect | Signed in as another account, or an identity linked to none |
| `SIGNING_NOT_FRESH` | redirect | No recent `auth_time` from the provider: offer the email code |
| `SIGNING_UNAVAILABLE` | `/auth/sign/` | No auth plugin, one too old, or a deprecated env provider |
| `SIGNING_DECLINED`, `SIGNING_FAILED`, `SIGNING_BAD_REQUEST` | `/auth/sign/` | The provider returned an error; something failed; the request was malformed |

Some providers send `auth_time` only when configured to. Until then their users get
`SIGNING_NOT_FRESH` and use the email code.

A proof names a person and a time, not what they are signing. A handler that records a signature
checks the content itself, for example against a fingerprint of what the client displayed.

## Service accounts

`Users.kind` has three values. A **service account** (`kind = service`) is a robot with an
identity of its own — a plan executor, a CI job — that presents an API key and holds narrow
roles, without the reach of a plugin principal or the standing of a person.

| | `human` | `plugin` | `service` |
|---|---|---|---|
| Signs in | yes (OIDC; session and OAuth tokens) | no | no |
| Authenticates with | session JWT, OAuth token, API key | API key, only with an approved `Plugins` row (`lookupKeyVerdict`) | API key alone; no `Plugins` row |
| Groups it sees | those its memberships reach | every group (`groupResolver`) | those its memberships reach |
| Workflow edges that admit it | `kind:human`, or a named role it holds | `kind:plugin`, or a named role it holds | only a named role it holds (there is no `kind:service`) |
| Can be delegated to | yes | no | yes (delegated tokens are the only tokens it holds) |

A service account is never offered as a mention, never registers plugin handlers
(`pluginIdentifier` refuses non-plugin keys), and OIDC sign-in refuses it like any
non-human account. The trail records it with `actor_kind = service`.

Create one with the operator command:

```sh
omni service-account --email mci-executor@localhost --group <path> \
  --role mci_executor --role search_user
```

`--email` is the account's identity, `--group` a `groups.path` value, and each `--role`
(repeatable, at least one) a role that already exists in that group. The command
(`cmd/omni/serviceaccount.go`) inserts the user with `kind = service` when absent and
refuses an existing row of another kind; refuses a missing group or role before writing
anything (a plugin's role templates are instantiated by `POST /plugins/enable` with that
group); ensures one membership per role; mints a key named `service:<email>`, storing only
its hash; and audits `service-account.issue`. It never creates a role or grants a
permission: what the account may do is exactly the roles named.

The key is printed once — store it now, it is not recoverable. It belongs in the consumer's
secrets file, never in an ini or a repository (see [Configuration](configuration.md)).
Re-running the command reuses the account and its memberships and mints another key;
`--rotate` deletes the account's existing keys first, so the old key stops working the
moment the new one is printed.

## Operators

An **operator** is a person who holds `system_admin` in the root `system`
group. Operators are named with one host command — the install step that
names the first operator, and the way back in when every admin has lost
access:

```sh
omni admin grant --email you@yourdomain
```

The address is normalised the same way sign-in normalises it, then:

- **You have signed in before** (`kind = human`): the command ensures a
  membership in the root `system` group with the `system_admin` role (no
  duplicate when it is already there), makes the cached permissions go
  stale like any other membership change, and writes an `admin.grant`
  audit event naming the user. Re-running changes nothing.
- **Another kind of account holds that email** (`service`, `plugin`): the
  command refuses, writing nothing — only a person can be an operator.
- **Nobody has signed in with that address yet**: the command ensures an
  exact-address `allow` signup rule for `system` / `system_admin` (an
  upsert — re-running changes nothing) and writes the same `admin.grant`
  event with the address in the message, so the first verified sign-in
  from that address creates the account as an admin.

So a fresh install goes: install the RPM, start the server, run the
command, sign in. Whoever can run the command can already read and write
the database, so it adds no new trust — and a sign-in method (an identity
provider connection) must be configured for the operator to sign in.
With the auth plugin, the very first sign-in also needs that plugin's
access request approved: see
[Deployment](deployment.md#when-the-first-sign-in-answers-internal-error).

An operator's account is as strong as the weakest sign-in method enabled
for that address: an email one-time-code connection, or an identity
provider marked as trusted for `email_verified`, can sign in as them.

## There is no master key

`SUPER_ADMIN_TOKEN` — the old shared operator secret — is removed. What was
it: a bearer token that admitted a principal with no user id, no database
lookup, and a bypass around every permission check. It authenticated nobody,
so it could never own what it created, and one shared value could not be
rotated per person or attributed per action.

Operators are people: whoever holds `system_admin` in the root `system`
group, checked by the same permission engine as everyone else — workflow
edges, group scoping, and personal tables all apply to an operator. An
operator signs in (SSO, then an API key or session JWT) and passes the
operator gates — the schema routes, the plugin lifecycle endpoints — with
their own credential.

The way back in when every admin has lost access is the host command from
[Operators](#operators) above — run on the machine that can already read
the database:

```sh
omni admin grant --email you@yourdomain
```

**Upgrade note.** Delete `SUPER_ADMIN_TOKEN` from each secrets file (the dev
`.env` files, `/etc/omni/secrets.env` in production, and the secrets-manager
entry). A leftover entry is tolerated — the server starts, logs one line
saying it is unused and can be deleted, and never reads the value — and the
stored `super_admin_token` row in `server_secrets` is deleted automatically
at start, so backups stop carrying a credential that no longer means
anything. Existing audit rows that say `super-admin` are history and are
not rewritten. The warning covers a leftover secrets-file entry only: a
stale `SUPER_ADMIN_TOKEN` export in the server's environment is neither read
nor reported.

## See also

- [Identity sources](plugins/auth/identity-sources.md) — connection
  versus driver, the connection settings, Vault end to end, secrets
  through Vault Agent.
- [Permissions & scoping](permissions-and-scoping.md) — what the resolved
  identity and its groups are checked against.
- [MCP](mcp.md) — the endpoint an AI client signs in to, and the header-key developer path.
- [Hooks & lifecycle](hooks-and-lifecycle.md) — where identity is read during a
  request (owner auto-fill, scoping).
- [Philosophy](philosophy.md) — *delegate auth; never store passwords*.
</content>
