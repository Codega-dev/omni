package main

import (
	"fmt"
	"log"
	"net/url"
	"strconv"
	"strings"
	"time"

	"example.com/omni/inischema"
	"example.com/omni/internal/schemaops"
	"example.com/omni/internal/serverini"
)

// serverConfig is the ONE place non-secret server configuration is read
// from, and it reads only ini files (see serverini.Files for the layers):
// the environment is never consulted, so a stale shell export cannot move
// the server onto another database or port. Hardcoded dev defaults fill
// keys no ini sets. All code reads config through this struct — never
// os.Getenv("PORT") / ("DATABASE_URL") / ... directly.
//
// Secrets (JWT_SECRET, GOOGLE_OAUTH_CLIENT_SECRET,
// B2_KEY_ID/B2_APP_KEY, DOPPLER_TOKEN, MCI_CHAT_TOKEN) NEVER flow through
// this struct; they come from the secrets file into Secrets (see
// secrets.go). A database role's password is a secret too: a configured
// DSN carries none, and the secrets file's PGPASSWORD fills it.
//
// **invariant:** no field is ever read from the environment.
type serverConfig struct {
	Port        string
	DatabaseURL string
	// BindAddr is the address the plain-HTTP listener binds: loopback
	// in production, all interfaces in dev (see configs/omni.dev.ini).
	BindAddr           string
	MigrateDatabaseURL string
	SchemaDir          string
	PluginsDir         string
	WebappDir          string
	// AppsDir is where published web app versions are copied on this
	// server; empty disables publishing. See configs/omni.ini.
	AppsDir string
	// AppsDomain is the domain group apps take their host from: the app
	// host of a group is <handle>.AppsDomain, and the app origin is that
	// host with the scheme and port of OAuthRedirectBase. Empty (the
	// default) turns group apps off: no request is routed by host, and
	// POST /apps/publish keeps refusing a non-root group. See
	// configs/omni.ini.
	AppsDomain            string
	TLSCertFile           string
	TLSKeyFile            string
	HTTPSPort             string
	CertbotEmail          string
	OAuthRedirectBase     string
	OAuthAllowedRedirects string
	// GoogleOAuthClientID is the public half of the Google OIDC client
	// (GOOGLE_OAUTH_CLIENT_ID); its secret is in the secrets file.
	GoogleOAuthClientID string
	// B2Bucket and B2Region (B2_BUCKET, B2_REGION) replace the bucket and
	// region of every @storage(backblaze, ...) adapter when set; blank
	// keeps the schema's values.
	B2Bucket  string
	B2Region  string
	StateFile string
	// MCIChatURL is the mci harness chat-completions URL (MCI_CHAT_URL).
	MCIChatURL string
	// MCIChatTimeoutSecs bounds one federated chat turn in seconds
	// (MCI_CHAT_TIMEOUT_SECS). Parsed at load; garbage falls back.
	MCIChatTimeoutSecs int
	// MCPResultLimit cuts one MCP tool result at this many bytes
	// (MCP_RESULT_LIMIT, the mcp_result_limit setting). Garbage falls back.
	MCPResultLimit int
	// QueryReplyLimit refuses a /query reply larger than this many bytes
	// with a REPLY_TOO_LARGE GraphQL error (QUERY_REPLY_LIMIT). A value
	// that does not parse or is not positive keeps the default, 8388608.
	QueryReplyLimit int
	// AuditRetentionYears is the hot-DB detach window in years
	// (AUDIT_RETENTION_YEARS). 1..30 accepted; garbage falls back.
	AuditRetentionYears int
	// SchemaEndpointsEnabled gates the operator /schema/* routes
	// (SCHEMA_ENDPOINTS): only the value "off" disables them.
	SchemaEndpointsEnabled bool
	// SchemaAutoMigrate gates the boot self-migrate step
	// (SCHEMA_AUTO_MIGRATE): only the value "off" skips it.
	SchemaAutoMigrate bool
	// BackupSockPath is the omni-backup daemon socket (OMNI_BACKUP_SOCK).
	BackupSockPath string
	// BackupStatePath is the daemon state file read for failure
	// descriptions (OMNI_BACKUP_STATE).
	BackupStatePath string
	// BackupMaxAge is the pre-migration RPO (OMNI_BACKUP_MAX_AGE).
	BackupMaxAge time.Duration
	// BackupTimeout bounds the pre-migration dump+upload (OMNI_BACKUP_TIMEOUT).
	BackupTimeout time.Duration
	// PluginPermissions gates plugin-denial handling (PLUGIN_PERMISSIONS):
	// "enforce" (default) denies an ungranted plugin call, "record" logs
	// and audits it as permission.observed and lets it proceed. Record
	// mode exists for the mci checker's dynamic pass and for migrating a
	// deployment; it is never the default.
	PluginPermissions string
	// PluginTrust decides which plugin rows are approved at install
	// (PLUGIN_TRUST): "packaged" (default) approves, and marks
	// Plugins.packaged, a row declared by a roster drop-in, the baseline
	// seed or dev checkout discovery when the row is created —
	// installing the package IS the trust decision; "manual" leaves
	// every row pending for an administrator. Official plugins are
	// installed this way wherever their source lives: mci ships from its
	// own repo, and its package installs a drop-in like any omni plugin
	// (in dev, DevSiblingPlugins discovers its checkout). Registration-
	// only rows (no drop-in: a remote third-party plugin, a hand-run
	// bridge) are never approved by policy under either value. Changing
	// the policy later is one-directional: manual → packaged approves
	// pending packaged rows on the next boot, packaged → manual
	// un-approves nothing (operator decisions stand). Any other value
	// refuses to load.
	PluginTrust string
	// DevSiblingPlugins lists official plugins' own checkouts beside the
	// omni checkout (OMNI_DEV_SIBLING_PLUGINS, comma-separated, relative
	// to the omni checkout unless absolute; the directory's base name is
	// the plugin's name). The dev supervisor discovers each one that
	// exists like a <repo>/plugins directory, so under PLUGIN_TRUST =
	// packaged it is approved and packaged on a dev box exactly as its
	// package would be on a real one. Read only when supervising (`omni
	// dev`); the production server never discovers checkouts.
	DevSiblingPlugins []string
}

// devDatabaseURL is the dev default: a stock local Postgres with the
// bootstrap superuser (scripts/dev-setup.sh), the same convention as the
// plugins' dev defaults. Production always sets a peer-auth DSN in
// /etc/omni/omni.ini.
const devDatabaseURL = "postgres://postgres:postgres@localhost:5432/omni?sslmode=disable"

// serverConfigFrom is the pure core of loadServerConfig: defaults overlaid
// with the merged ini pairs. Pure so tests pin it without touching files.
func serverConfigFrom(ini map[string]string) serverConfig {
	cfg := serverConfig{
		Port:                   "8080",
		BindAddr:               "127.0.0.1",
		DatabaseURL:            devDatabaseURL,
		MigrateDatabaseURL:     "",
		SchemaDir:              "schema",
		PluginsDir:             "",
		WebappDir:              "",
		AppsDir:                "",
		AppsDomain:             "",
		TLSCertFile:            "",
		TLSKeyFile:             "",
		HTTPSPort:              "",
		CertbotEmail:           "admin@codega.io",
		OAuthRedirectBase:      "https://codega.io",
		OAuthAllowedRedirects:  "",
		StateFile:              "",
		MCIChatURL:             "http://127.0.0.1:11500/v1/chat/completions",
		MCIChatTimeoutSecs:     600,
		MCPResultLimit:         262144,
		QueryReplyLimit:        8388608,
		AuditRetentionYears:    7,
		SchemaEndpointsEnabled: true,
		SchemaAutoMigrate:      true,
		BackupSockPath:         "/run/omni-backup/omni-backup.sock",
		BackupStatePath:        "/var/lib/omni-backup/state.json",
		BackupMaxAge:           15 * time.Minute,
		BackupTimeout:          10 * time.Minute,
		PluginPermissions:      "enforce",
		PluginTrust:            "packaged",
		DevSiblingPlugins:      []string{"../mci"},
	}
	if ini != nil {
		if v, ok := ini["PORT"]; ok && v != "" {
			cfg.Port = v
		}
		if v, ok := ini["BIND_ADDR"]; ok && v != "" {
			cfg.BindAddr = v
		}
		if v, ok := ini["DATABASE_URL"]; ok && v != "" {
			cfg.DatabaseURL = v
		}
		if v, ok := ini["MIGRATE_DATABASE_URL"]; ok && v != "" {
			cfg.MigrateDatabaseURL = v
		}
		if v, ok := ini["OMNI_SCHEMA_DIR"]; ok && v != "" {
			cfg.SchemaDir = v
		}
		if v, ok := ini["OMNI_PLUGINS_DIR"]; ok && v != "" {
			cfg.PluginsDir = v
		}
		if v, ok := ini["OMNI_WEBAPP_DIR"]; ok && v != "" {
			cfg.WebappDir = v
		}
		if v, ok := ini["OMNI_APPS_DIR"]; ok && v != "" {
			cfg.AppsDir = v
		}
		if v, ok := ini["OMNI_APPS_DOMAIN"]; ok && strings.TrimSpace(v) != "" {
			cfg.AppsDomain = strings.TrimSpace(v)
		}
		if v, ok := ini["TLS_CERT_FILE"]; ok && v != "" {
			cfg.TLSCertFile = v
		}
		if v, ok := ini["TLS_KEY_FILE"]; ok && v != "" {
			cfg.TLSKeyFile = v
		}
		if v, ok := ini["HTTPS_PORT"]; ok && v != "" {
			cfg.HTTPSPort = v
		}
		if v, ok := ini["CERTBOT_EMAIL"]; ok && strings.TrimSpace(v) != "" {
			cfg.CertbotEmail = strings.TrimSpace(v)
		}
		if v, ok := ini["OAUTH_REDIRECT_BASE"]; ok && v != "" {
			cfg.OAuthRedirectBase = v
		}
		if v, ok := ini["OAUTH_ALLOWED_REDIRECTS"]; ok && v != "" {
			cfg.OAuthAllowedRedirects = v
		}
		if v, ok := ini["GOOGLE_OAUTH_CLIENT_ID"]; ok && strings.TrimSpace(v) != "" {
			cfg.GoogleOAuthClientID = strings.TrimSpace(v)
		}
		if v, ok := ini["B2_BUCKET"]; ok {
			cfg.B2Bucket = strings.TrimSpace(v)
		}
		if v, ok := ini["B2_REGION"]; ok {
			cfg.B2Region = strings.TrimSpace(v)
		}
		if v, ok := ini["STATE_FILE"]; ok && v != "" {
			cfg.StateFile = v
		}
		if v, ok := ini["MCI_CHAT_URL"]; ok && strings.TrimSpace(v) != "" {
			cfg.MCIChatURL = strings.TrimSpace(v)
		}
		if v, ok := ini["MCI_CHAT_TIMEOUT_SECS"]; ok && strings.TrimSpace(v) != "" {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				cfg.MCIChatTimeoutSecs = n
			}
		}
		if v, ok := ini["MCP_RESULT_LIMIT"]; ok && strings.TrimSpace(v) != "" {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				cfg.MCPResultLimit = n
			}
		}
		if v, ok := ini["QUERY_REPLY_LIMIT"]; ok && strings.TrimSpace(v) != "" {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 {
				cfg.QueryReplyLimit = n
			}
		}
		if v, ok := ini["AUDIT_RETENTION_YEARS"]; ok && strings.TrimSpace(v) != "" {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 0 && n <= 30 {
				cfg.AuditRetentionYears = n
			}
		}
		if v, ok := ini["SCHEMA_ENDPOINTS"]; ok {
			cfg.SchemaEndpointsEnabled = strings.TrimSpace(v) != "off"
		}
		if v, ok := ini["SCHEMA_AUTO_MIGRATE"]; ok {
			cfg.SchemaAutoMigrate = strings.TrimSpace(v) != "off"
		}
		if v, ok := ini["OMNI_BACKUP_SOCK"]; ok && strings.TrimSpace(v) != "" {
			cfg.BackupSockPath = strings.TrimSpace(v)
		}
		if v, ok := ini["OMNI_BACKUP_STATE"]; ok && strings.TrimSpace(v) != "" {
			cfg.BackupStatePath = strings.TrimSpace(v)
		}
		if v, ok := ini["OMNI_BACKUP_MAX_AGE"]; ok && strings.TrimSpace(v) != "" {
			if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil && d > 0 {
				cfg.BackupMaxAge = d
			}
		}
		if v, ok := ini["OMNI_BACKUP_TIMEOUT"]; ok && strings.TrimSpace(v) != "" {
			if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil && d > 0 {
				cfg.BackupTimeout = d
			}
		}
		if v, ok := ini["PLUGIN_PERMISSIONS"]; ok && strings.TrimSpace(v) != "" {
			if strings.TrimSpace(v) == "record" {
				cfg.PluginPermissions = "record"
			} else {
				cfg.PluginPermissions = "enforce"
			}
		}
		if v, ok := ini["PLUGIN_TRUST"]; ok && strings.TrimSpace(v) != "" {
			trust, err := parsePluginTrust(v)
			if err != nil {
				log.Fatalf("omni: %v", err)
			}
			cfg.PluginTrust = trust
		}
		if v, ok := ini["OMNI_DEV_SIBLING_PLUGINS"]; ok && strings.TrimSpace(v) != "" {
			var dirs []string
			for _, d := range strings.Split(v, ",") {
				if d = strings.TrimSpace(d); d != "" {
					dirs = append(dirs, d)
				}
			}
			cfg.DevSiblingPlugins = dirs
		}
	}
	return cfg
}

// parsePluginTrust maps a raw PLUGIN_TRUST value to its canonical form.
// "packaged" trusts a packaged plugin at install (the install is the
// trust decision); "manual" leaves every row pending for an
// administrator. Any other value is refused with an error naming both,
// and the caller (serverConfigFrom) refuses to load.
func parsePluginTrust(raw string) (string, error) {
	switch v := strings.TrimSpace(raw); v {
	case "packaged", "manual":
		return v, nil
	default:
		return "", fmt.Errorf("PLUGIN_TRUST = %q is not one of packaged, manual", v)
	}
}

// domain returns the hostname of OAuthRedirectBase (the per-customer
// domain provision uses for TLS and backup scoping), falling back to
// "codega.io" when empty or unparseable.
func (cfg serverConfig) domain() string {
	u, err := url.Parse(cfg.OAuthRedirectBase)
	if err != nil || u.Hostname() == "" {
		return "codega.io"
	}
	return u.Hostname()
}

// loadServerConfig merges the ini layers (serverini.Files) over hardcoded
// dev defaults, then applies what `omni dev` put on this server's command
// line (launch). Before returning, the merged pairs are checked against
// the schema derived from the shipped file: unknown keys (typos the
// loader would silently ignore) and mistyped values log warnings, never
// errors — a bad key must surface, never brick a restart.
func loadServerConfig() serverConfig {
	files := serverini.Files(launch.RepoDir)
	ini := inischema.ReadConfigMerged(files.Read...)
	if files.Schema != "" {
		if fields, err := inischema.ParseIniSchema(files.Schema); err != nil {
			log.Printf("omni: config schema %s: %v", files.Schema, err)
		} else {
			for _, w := range inischema.CheckPairs(ini, fields) {
				log.Printf("omni: %s", w)
			}
		}
	}
	cfg := serverConfigFrom(ini)
	if launch.Port != "" {
		cfg.Port = launch.Port
	}
	if launch.SchemaDir != "" {
		cfg.SchemaDir = launch.SchemaDir
	}
	return cfg
}

// resolveDatabaseURL resolves DATABASE_URL through the same layers as the
// server boot path. One-shot CLIs (apikey, bootstrap, signup-rule,
// migrate-*) use this so they never reimplement DSN defaults.
func resolveDatabaseURL() string {
	return loadServerConfig().DatabaseURL
}

// backupPolicy builds the pre-migration backup policy from this config's
// OMNI_BACKUP_* fields. cmd/omni callers (boot self-migrate, /schema/apply)
// use this so they never read the environment directly —
// schemaops.DefaultBackupPolicy (ini-direct, for one-shot CLIs without a
// serverConfig) carries the same defaults.
func (cfg serverConfig) backupPolicy() schemaops.BackupPolicy {
	return schemaops.BackupPolicy{
		SockPath:  cfg.BackupSockPath,
		StatePath: cfg.BackupStatePath,
		MaxAge:    cfg.BackupMaxAge,
		Timeout:   cfg.BackupTimeout,
	}
}
