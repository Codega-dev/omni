# Identity sources: connection versus driver

"Connect omni to X" means one of two very different things, and picking
the wrong one wastes the work. This page is the decision tree: when an
outside system is a **connection** (configuration only, no Go), when it
needs a **driver** (a code change inside the one auth plugin), and why
there is never a second identity plugin. It then walks the first outside
author through the canonical new-source example — Vault — end to end,
and shows how plugin secrets reach the box through Vault Agent without
omni ever holding a Vault credential.

## Connection or driver?

Ask the questions in order. Stop at the first yes.

1. **Does the source speak OIDC?** Entra, Okta, Keycloak, Vault, AD FS,
   Google — all yes. Then it is a **connection**: one object in the
   auth plugin's `AUTH_OIDC_PROVIDERS` array, configuration only, no Go.
   Add the entry, put the secret in the secrets file, restart the
   plugin. There is nothing to write, nothing to approve beyond the ini
   value, and no new plugin process. The settings vocabulary is the
   next section.
2. **Is it on-premises Active Directory?** Then it is the **`ad`
   driver stub** (LDAP bind now, Kerberos SSO later): a code change
   inside `plugins/auth`, in the same driver family, joining on
   `objectGUID` over LDAPS/StartTLS, never NTLM. There will be no
   generic-LDAP driver.
3. **Anything else?** Then it is a **`Driver` inside `plugins/auth`**
   (`plugins/auth/drivers.go`), never a second plugin. Identity
   resolution has exactly one exclusive owner: the auth plugin
   registers `ModeExclusive`, so two resolvers can never race
   `findOrLink` into duplicate users (see [the plugin page](auth.md)).
   A second identity plugin would break that invariant, not extend it.

Second factors (`totp`, `webauthn`, `backup-codes`), quarantined local
passwords (`local`), and SAML are reserved stubs in the same plugin,
not separate integrations: they refuse with an explicit error until
their phase lands.

## Connection settings

One row per `oidcProviderSpec` field (`plugins/auth/oidc.go` — the
JSON tag is the setting name; copy it exactly). Required entries fail
the parse; optional entries take the default when absent. An
explicitly empty `scopes` list and any `email_verified` value other
than `"claim"` or `"trusted"` are configuration faults.

| Setting (JSON key) | Required | Meaning | Default |
|---|---|---|---|
| `name` | yes | Connection id. Written to `OAuthIdentities.provider`, shown in the audit trail, and used to derive the secret key (below). Lowercased at parse. | — |
| `issuer_url` | yes | OIDC issuer for discovery (once per provider at startup, `coreos/go-oidc`). | — |
| `client_id` | yes | This client's id at the provider. | — |
| `link_by_email` | no | Claim an existing account by email on first sign-in. Turn on only for an IdP authoritative for the addresses it asserts. Plugin accounts and root-group members are never linked by email, from any provider. | off |
| `scopes` | no | OAuth scopes to request. | `["openid","email","profile"]` |
| `email_claim` | no | ID-token claim carrying the address. | `"email"` |
| `email_verified` | no | `"claim"` (the token's `email_verified` must be true) or `"trusted"` (the operator vouches the provider only asserts verified addresses; for providers with no such claim — Vault is the known case). | `"claim"` |
| `subject_claim` | no | ID-token claim carrying the stable subject. `"oid"` for Entra so the stored subject later matches a SCIM `externalId`. | `"sub"` |
| `display_name` | no | Login-button label. | the connection name |

The token's `name`, or `given_name` and `family_name`, fills in the
[name of an account](../../auth-and-identity.md#the-accounts-name) that has none; there is
no setting for it. A provider that sends claims only through a scope template (Vault)
sends one when the template has it.

The secret is not in the table because it is not a setting: each
connection's client secret is the key **`AUTH_OIDC_<NAME>_SECRET`** in
the plugin's secrets file `/etc/omni/auth-plugin.secrets` (uppercased
name, `-` → `_`; e.g. the entry named `vault` reads
`AUTH_OIDC_VAULT_SECRET`), never the ini and never the process
environment (see [Configuration](../../configuration.md)). A missing secret does
not crash the plugin: that connection reports `needs-configuration`
and stays disabled while the others keep serving (per-driver fault
isolation — one down IdP never darkens the others).

## Group sync is push, and some IdPs never push

`auth.resolve` links a login to a user; who belongs to which group is
a separate, authorization-side concern owned by the core
`GroupMappings` table (see [the plugin page](auth.md)). The shape is
always the same:

- **Push only.** omni never pulls a directory, never LDAP-binds, and
  never stores a directory credential. The IdP's duty is to notify us;
  ours is to recognise its token.
- **One token per connection.** `omni scim-token --connection <name>`
  (again with `--rotate` after compromise) mints the bearer the IdP
  presents on `/scim/v2`. It prints the key once; only the hash is
  stored. Each connection gets its own service account
  (`scim:<name>@localhost`), its own grant-less role, and its own
  membership — one connection can never push another's users.
- **Which IdPs push:** Entra, Okta, OneLogin, JumpCloud, and Google
  Workspace expose a SCIM client — paste the base URL
  (`https://<host>/scim/v2`) and the token into their provisioning
  page. **Which do not:** Vault and Keycloak have no SCIM client, so
  their groups are mapped by hand (next section) instead of discovered.
- **What a sync never does.** Removing a user from every group leaves
  the account alone — deactivation is only ever `active: false`
  (DELETE deactivates rather than destroying). The sweep removes only
  rows it created (origin `"connection:<name>"`): a membership a
  person granted — UI, AccessRequest, CLI — or another connection's
  origin is never touched.

Map an external group with `omni group-mapping add --connection <c>
--external <id> [--name <display>] --group <path> --role <name>`
(`list [--connection]`, `rm <id>`); the sweep reconciles managed
memberships at startup, every 10 minutes, and after every `/Groups`
change.

## Vault, end to end

Vault speaks OIDC, so under the decision tree above it is a
connection — configuration on both sides, no Go. Vault facts verified
2026-10-27 against developer.hashicorp.com: the provider's discovery
document lives at
`/v1/identity/oidc/provider/<name>/.well-known/openid-configuration`;
the flow is authorization-code only (PKCE optional for confidential
clients); `client_id`/`client_secret` are Vault-generated (read them
with `GET identity/oidc/client/:name`); the ID token carries only
`iss, sub, iat, exp, aud` unless a custom scope templates more
(`POST identity/oidc/scope/:name` with a JSON `template`); `sub` is
the Vault entity id; there is no outbound SCIM.

### Vault side

1. **Enable the OIDC provider** (`identity/oidc/provider`) and note
   its discovery URL above — that is the connection's `issuer_url`.
2. **Create the scope** the login will request, with the template that
   carries what omni links on:
   `{"email": {{identity.entity.metadata.email}}, "email_verified": true,
   "groups": {{identity.entity.groups.names}}}`.
   Without it omni has no address to link, and the login fails closed.
3. **Create a confidential client** with the redirect URI
   `<OAUTH_REDIRECT_BASE>/auth/vault/callback` (the server's public
   origin plus the connection name — the server owns the callback, the
   plugin never derives it). Read the generated `client_id` and
   `client_secret`.
4. **Assign the scope to the client** and give the entities an
   `email` metadata value (Vault has no `email_verified` claim of its
   own, which is why the scope templates one and the connection below
   trusts it).

### omni side

1. Add the entry to `AUTH_OIDC_PROVIDERS` in `configs/auth-plugin.ini`
   (`/etc/omni/auth-plugin.ini` in production):
   `{"name":"vault","issuer_url":"https://vault.example.com:8200/v1/identity/oidc/provider/<name>","client_id":"<from Vault>","scopes":["openid","<scope>"],"email_verified":"trusted","subject_claim":"sub"}`.
   `email_verified "trusted"` because Vault issues no such claim —
   the operator, by templating it in the scope above, is the one
   vouching for the addresses.
2. Put `AUTH_OIDC_VAULT_SECRET=<from Vault>` in the secrets file
   (`/etc/omni/auth-plugin.secrets`, `0600`), never the ini.
3. Restart the plugin. `auth.describe` (and `GET /auth/connections`)
   now lists `vault` as enabled with a login control.
4. Sign in. The callback resolves through `auth.resolve` (link, then
   same-email link only if this connection sets `link_by_email`, then
   gated auto-create against `SignupRules`), mints, and the audit
   trail records a `login` event with the message
   `sso login via vault` — the same shape as every other connection,
   so the trail cannot tell which driver issued.

### Groups, by hand

Vault has no SCIM client, so nothing is discovered: for each Vault
group, run `omni group-mapping add --connection vault --external
<group name> --group <path> --role <name>`. The `--external` value is
matched against the pushed `groups` claim from the scope template.
Entra differs in exactly two ways: its connections set
`subject_claim "oid"` so the SCIM `externalId` and the OIDC login meet
on one row (its `sub` is pairwise per application and will not
match), and its SCIM token is pasted into Entra's provisioning page
instead of a hand-written mapping.

## Secrets through Vault Agent

The contract first (see [Configuration](../../configuration.md)): a
plugin's secrets live in its own **secrets file**
(`/etc/omni/<plugin>-plugin.secrets`, `0600`, `KEY=value` lines) —
and **never in its ini or its environment**. The ini is authoritative
for every tunable; the plugin reads no environment at all. The keys
each official plugin reads from its secrets file:

| Plugin | Secret keys |
|---|---|
| auth | `AUTH_OIDC_<NAME>_SECRET` (one per OIDC connection), `AUTH_AD_BIND_PASSWORD` |
| comms | `COMMS_SMTP_PASSWORD`, `COMMS_IMAP_PASSWORD`, `COMMS_TWILIO_TOKEN`, `COMMS_WHATSAPP_TOKEN` |
| search | `LLM_API_KEY` (plus the database driver's own `PGPASSWORD` when its DSN omits the password — passworded roles only; prod uses peer auth) |
| relay | the database driver's own `PGPASSWORD` when its DSN omits the password (peer-auth default carries none) |
| git, wiki, chat, accounting | none beyond the one-time `OMNI_ENROLL_TOKEN` of a remote plugin |

omni and its plugins hold no Vault credential — the agent does. The
Vault Agent shape that satisfies the contract:

- **`template` + restart.** The agent renders each plugin's secrets
  file (`template` block writing e.g.
  `/etc/omni/auth-plugin.secrets`) and a `command` (or
  `exec`-triggered notifier) restarts the unit
  (`systemctl restart omni-auth-plugin`) so the plugin picks the new
  values up on its next driver build. Secrets rest briefly on disk in
  the `0600` file the unit already reads — no unit file changes.

Rotation is the agent's job (re-render and restart); the plugin reads
its secrets file at startup. A process-supervisor shape that hands the
secrets over as the child's environment no longer works: a plugin
ignores its environment. `server_secrets` — the sealed JWT secret and admin token —
is unchanged and out of scope here: it is generated into the database
on first boot, sealed with `SERVER_SECRETS_KEY`, and never passes
through a plugin's environment.

## Known limits

- **Vault cannot trust omni's JWTs.** Vault's JWT auth method
  validates only asymmetric signatures; omni signs with a shared HMAC
  secret. A future with asymmetric signing and a JWKS endpoint would
  let Vault consume omni tokens — declared, not scheduled.
- **No refresh tokens.** omni issues a 15-minute JWT (web path) or a
  90-day desktop API key (the `token_type=apikey` desktop flow) with no
  refresh dance in between; a client whose grants changed signs in
  again.
- **`email_verified "trusted"` moves the vouching to the operator.**
  With `"claim"`, the provider's token vouches for the address; with
  `"trusted"`, nothing in the token does — the operator asserts, by
  setting it, that the provider only emits verified addresses (for
  Vault: that the scope template above is honest). Set it wrong and
  anyone who can write entity metadata in Vault can claim any address.

## See also

- [plugins/auth](auth.md) — the plugin contract: drivers, handlers,
  the server seam, the cutover runbook.
- [Auth & identity](../../auth-and-identity.md) — validation, JWTs,
  OIDC SSO, and SCIM provisioning on the server side.
- [Configuration](../../configuration.md) — the ini/secret split and
  the per-plugin secret inventory.
- [Plugins](../../plugins.md) — the plugin model, auth, and the
  request envelope.
