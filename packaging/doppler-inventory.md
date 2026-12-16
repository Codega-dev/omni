# Doppler secret inventory (names only — never values)

Source of truth for every production secret. `omni provision`
(`cmd/omni/provision.go:ensureSecrets`) renders these into scoped
`0600` files; anything not listed here has no secret-manager path and
must not exist on a box. Adding a secret = one row below + one
`writeEnvFileOptional` entry (+ `ConfigSecret` declaration for plugin
config). Values live in Doppler (`prd` config) and root `.env` (dev);
this file is safe to commit.

| Doppler name | Rendered to | Consumed by | Required? |
|---|---|---|---|
| `DO_API_TOKEN` | `/etc/letsencrypt/do-credentials.ini` | provision (TLS DNS-01) | yes, fresh boxes |
| `B2_FILES_KEY_ID` / `B2_FILES_APP_KEY` | `secrets.env` | server (file storage) | yes |
| `B2_BACKUP_KEY_ID` / `B2_BACKUP_APP_KEY` | `backup.env` | backup agent, cert hook | yes |
| `GOOGLE_OAUTH_CLIENT_SECRET` | `secrets.env` | server (SSO) | if SSO |
| `MCI_CHAT_TOKEN` | `secrets.env` (appended, optional) | server (chat bridge) | no |
| `SERVER_SECRETS_KEY` | `secrets.env` (appended) | server (seals the `server_secrets` rows) | yes, `omni deploy` refuses without it: otherwise every database backup holds the JWT key and admin token in plaintext. 32 random bytes, base64 (`openssl rand -base64 32`). Losing it after rows are sealed stops a restored server from booting, so keep it only in Doppler, never beside the backups. |
| `COMMS_SMTP_PASSWORD` | `comms-plugin.secrets` | comms plugin | if SMTP auth |
| `COMMS_IMAP_PASSWORD` | `comms-plugin.secrets` | comms plugin | if IMAP |
| `COMMS_TWILIO_TOKEN` | `comms-plugin.secrets` | comms plugin | if Twilio |
| `COMMS_WHATSAPP_TOKEN` | `comms-plugin.secrets` | comms plugin | if WhatsApp |
| `LLM_API_KEY` | `search-plugin.secrets` | search plugin (summarize) | if summarize |
| `SEARCH_DATABASE_PASSWORD` | `search-plugin.secrets` as `PGPASSWORD` | search plugin | only if passworded (prod uses peer auth); the URL itself is ini config |
| `RELAY_DATABASE_PASSWORD` | `relay-plugin.secrets` as `PGPASSWORD` | relay plugin | only if passworded (prod uses peer auth); the URL itself is ini config |
| Storage-backend keys (`AWS_*`, `CLOUDINARY_*`, `DROPBOX_*`, `ONEDRIVE_*`, `GOOGLE_SERVICE_ACCOUNT_FILE`) | the server secrets file (`.env` in dev, `/etc/omni/secrets.env` in prod) | server (storage adapters) | only the enabled backend |

Deliberately NOT here: `JWT_SECRET` (generated into
the `server_secrets` DB table on first boot, sealed with `SERVER_SECRETS_KEY`
when it is set); `DOPPLER_TOKEN` (per-droplet
service token, created in Doppler, written to `/etc/omni/doppler.token`
(root, 0600) by `omni deploy` or by cloud-init user data — the single injected
secret; `omni provision` reads the file and hands the token only to the doppler
child process); peer-auth DSNs (no password, live
in the `.ini` files); `ADMIN_EMAIL` (manual `signup-rule` seeding helper).

## `.ini` configuration (not in Doppler)

Strict split: the domain, the certbot email, and the Google OAuth client id
are configuration and live in `omni.ini`, never in Doppler. `omni provision`
reads them via `loadServerConfig()` (`cfg.domain()`, `cfg.CertbotEmail`).

| Name | Ini key | Default | Consumed by |
|---|---|---|---|
| per-customer domain | `OAUTH_REDIRECT_BASE` (`https://<domain>`) | `https://codega.io` | server (SSO redirect base); provision (TLS cert paths, backup prefix scoping) |
| certbot email | `CERTBOT_EMAIL` | `admin@codega.io` | provision (certbot `-m`) |
| Google OAuth client id (public) | `GOOGLE_OAUTH_CLIENT_ID` | unset | server (SSO) |

## Buckets (not in Doppler)

Bucket names and the region are config, not secrets, and the secret manager
carries no rows for them. They come from the Backblaze application keys:
each key must be limited to exactly one bucket, and `omni deploy` asks
Backblaze (`b2_authorize_account`) which bucket and region a key belongs to.

| From the key pair | Written to | Consumed as |
|---|---|---|
| `B2_FILES_KEY_ID` / `B2_FILES_APP_KEY`: its bucket | `omni.ini` `B2_BUCKET` | replaces the bucket of every `@storage(backblaze, ...)` in the schema |
| `B2_FILES_*`: the region of its S3 endpoint | `omni.ini` `B2_REGION` | replaces the region of every `@storage(backblaze, ...)` |
| `B2_BACKUP_KEY_ID` / `B2_BACKUP_APP_KEY`: its bucket | `backup.ini` `B2_BACKUP_BUCKET` | the backup agent's bucket |

Each key needs `listBuckets`, `listFiles`, `readFiles`, `writeFiles` and
`deleteFiles`, and the two keys must be for two different buckets. Deploy
refuses, naming the Doppler secret, when a key is rejected, is not limited to
one bucket, lacks a capability, or both keys name one bucket. When
`B2_BUCKET` or `B2_REGION` is blank (a dev checkout) the schema's own bucket
and region are used.
