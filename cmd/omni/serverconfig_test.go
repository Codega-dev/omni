package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"example.com/omni/inischema"
)

// Defaults: an empty ini map yields the hardcoded dev defaults.
func TestServerConfigDefaults(t *testing.T) {
	cfg := serverConfigFrom(map[string]string{})
	if cfg.Port != "8080" {
		t.Errorf("Port = %q, want 8080", cfg.Port)
	}
	if cfg.BindAddr != "127.0.0.1" {
		t.Errorf("BindAddr = %q, want 127.0.0.1", cfg.BindAddr)
	}
	if cfg.DatabaseURL != devDatabaseURL {
		t.Errorf("DatabaseURL = %q", cfg.DatabaseURL)
	}
	if cfg.SchemaDir != "schema" {
		t.Errorf("SchemaDir = %q, want schema", cfg.SchemaDir)
	}
	if cfg.MigrateDatabaseURL != "" {
		t.Errorf("MigrateDatabaseURL = %q, want empty", cfg.MigrateDatabaseURL)
	}
	if cfg.PluginsDir != "" {
		t.Errorf("PluginsDir = %q, want empty", cfg.PluginsDir)
	}
	if cfg.WebappDir != "" {
		t.Errorf("WebappDir = %q, want empty", cfg.WebappDir)
	}
	if cfg.AppsDir != "" {
		t.Errorf("AppsDir = %q, want empty (publishing off by default)", cfg.AppsDir)
	}
	if cfg.TLSCertFile != "" || cfg.TLSKeyFile != "" || cfg.HTTPSPort != "" {
		t.Errorf("TLS trio = %q/%q/%q, want all empty", cfg.TLSCertFile, cfg.TLSKeyFile, cfg.HTTPSPort)
	}
	if cfg.OAuthRedirectBase != "https://codega.io" {
		t.Errorf("OAuthRedirectBase = %q", cfg.OAuthRedirectBase)
	}
	if cfg.OAuthAllowedRedirects != "" {
		t.Errorf("OAuthAllowedRedirects = %q, want empty", cfg.OAuthAllowedRedirects)
	}
	if cfg.StateFile != "" {
		t.Errorf("StateFile = %q, want empty", cfg.StateFile)
	}
	if cfg.MCIChatURL != "http://127.0.0.1:11500/v1/chat/completions" {
		t.Errorf("MCIChatURL = %q", cfg.MCIChatURL)
	}
	if cfg.MCIChatTimeoutSecs != 600 {
		t.Errorf("MCIChatTimeoutSecs = %d, want 600", cfg.MCIChatTimeoutSecs)
	}
	if cfg.AuditRetentionYears != 7 {
		t.Errorf("AuditRetentionYears = %d, want 7", cfg.AuditRetentionYears)
	}
	if !cfg.SchemaEndpointsEnabled {
		t.Error("SchemaEndpointsEnabled = false, want default true")
	}
	if !cfg.SchemaAutoMigrate {
		t.Error("SchemaAutoMigrate = false, want default true")
	}
	if cfg.BackupSockPath != "/run/omni-backup/omni-backup.sock" {
		t.Errorf("BackupSockPath = %q", cfg.BackupSockPath)
	}
	if cfg.BackupStatePath != "/var/lib/omni-backup/state.json" {
		t.Errorf("BackupStatePath = %q", cfg.BackupStatePath)
	}
	if cfg.BackupMaxAge != 15*time.Minute {
		t.Errorf("BackupMaxAge = %v, want 15m", cfg.BackupMaxAge)
	}
	if cfg.BackupTimeout != 10*time.Minute {
		t.Errorf("BackupTimeout = %v, want 10m", cfg.BackupTimeout)
	}
}

// Ini values win over the hardcoded defaults.
func TestServerConfigIniWinsOverDefaults(t *testing.T) {
	ini := map[string]string{
		"PORT":                    "9090",
		"BIND_ADDR":               "0.0.0.0",
		"DATABASE_URL":            "postgres:///omni_test",
		"OMNI_SCHEMA_DIR":         "testdata/schema",
		"OMNI_PLUGINS_DIR":        "/tmp/plugins.d",
		"OMNI_WEBAPP_DIR":         "/tmp/webapp",
		"OMNI_APPS_DIR":           "/tmp/apps",
		"TLS_CERT_FILE":           "/tmp/cert.pem",
		"TLS_KEY_FILE":            "/tmp/key.pem",
		"HTTPS_PORT":              "8443",
		"OAUTH_REDIRECT_BASE":     "https://example.test",
		"OAUTH_ALLOWED_REDIRECTS": "https://app.example.test/",
		"STATE_FILE":              "/tmp/state.json",
		"GOOGLE_OAUTH_CLIENT_ID":  "client.apps.test",
		"MIGRATE_DATABASE_URL":    "postgres:///omni_ddl",
		"MCI_CHAT_URL":            "http://harness.test/v1/chat/completions",
		"MCI_CHAT_TIMEOUT_SECS":   "30",
		"AUDIT_RETENTION_YEARS":   "3",
		"SCHEMA_ENDPOINTS":        "off",
		"SCHEMA_AUTO_MIGRATE":     "off",
		"OMNI_BACKUP_SOCK":        "/tmp/backup.sock",
		"OMNI_BACKUP_STATE":       "/tmp/backup-state.json",
		"OMNI_BACKUP_MAX_AGE":     "5m",
		"OMNI_BACKUP_TIMEOUT":     "2m",
	}
	cfg := serverConfigFrom(ini)
	if cfg.Port != "9090" {
		t.Errorf("Port = %q, want 9090", cfg.Port)
	}
	if cfg.BindAddr != "0.0.0.0" {
		t.Errorf("BindAddr = %q, want 0.0.0.0", cfg.BindAddr)
	}
	if cfg.DatabaseURL != "postgres:///omni_test" {
		t.Errorf("DatabaseURL = %q", cfg.DatabaseURL)
	}
	if cfg.SchemaDir != "testdata/schema" {
		t.Errorf("SchemaDir = %q", cfg.SchemaDir)
	}
	if cfg.PluginsDir != "/tmp/plugins.d" {
		t.Errorf("PluginsDir = %q", cfg.PluginsDir)
	}
	if cfg.WebappDir != "/tmp/webapp" {
		t.Errorf("WebappDir = %q", cfg.WebappDir)
	}
	if cfg.AppsDir != "/tmp/apps" {
		t.Errorf("AppsDir = %q", cfg.AppsDir)
	}
	if cfg.TLSCertFile != "/tmp/cert.pem" || cfg.TLSKeyFile != "/tmp/key.pem" || cfg.HTTPSPort != "8443" {
		t.Errorf("TLS trio = %q/%q/%q", cfg.TLSCertFile, cfg.TLSKeyFile, cfg.HTTPSPort)
	}
	if cfg.OAuthRedirectBase != "https://example.test" {
		t.Errorf("OAuthRedirectBase = %q", cfg.OAuthRedirectBase)
	}
	if cfg.OAuthAllowedRedirects != "https://app.example.test/" {
		t.Errorf("OAuthAllowedRedirects = %q", cfg.OAuthAllowedRedirects)
	}
	if cfg.StateFile != "/tmp/state.json" {
		t.Errorf("StateFile = %q", cfg.StateFile)
	}
	if cfg.GoogleOAuthClientID != "client.apps.test" {
		t.Errorf("GoogleOAuthClientID = %q", cfg.GoogleOAuthClientID)
	}
	if cfg.MigrateDatabaseURL != "postgres:///omni_ddl" {
		t.Errorf("MigrateDatabaseURL = %q", cfg.MigrateDatabaseURL)
	}
	if cfg.MCIChatURL != "http://harness.test/v1/chat/completions" {
		t.Errorf("MCIChatURL = %q", cfg.MCIChatURL)
	}
	if cfg.MCIChatTimeoutSecs != 30 {
		t.Errorf("MCIChatTimeoutSecs = %d, want 30", cfg.MCIChatTimeoutSecs)
	}
	if cfg.AuditRetentionYears != 3 {
		t.Errorf("AuditRetentionYears = %d, want 3", cfg.AuditRetentionYears)
	}
	if cfg.SchemaEndpointsEnabled {
		t.Error("SchemaEndpointsEnabled = true, want false for SCHEMA_ENDPOINTS=off")
	}
	if cfg.SchemaAutoMigrate {
		t.Error("SchemaAutoMigrate = true, want false for SCHEMA_AUTO_MIGRATE=off")
	}
	if cfg.BackupSockPath != "/tmp/backup.sock" {
		t.Errorf("BackupSockPath = %q", cfg.BackupSockPath)
	}
	if cfg.BackupStatePath != "/tmp/backup-state.json" {
		t.Errorf("BackupStatePath = %q", cfg.BackupStatePath)
	}
	if cfg.BackupMaxAge != 5*time.Minute {
		t.Errorf("BackupMaxAge = %v, want 5m", cfg.BackupMaxAge)
	}
	if cfg.BackupTimeout != 2*time.Minute {
		t.Errorf("BackupTimeout = %v, want 2m", cfg.BackupTimeout)
	}
}

// PluginTrust defaults to packaged (installed plugins are trusted at
// install); both valid values round-trip; blank selects the default;
// anything else is refused with an error naming both valid values (and
// serverConfigFrom refuses to load it — see parsePluginTrust).
func TestServerConfigPluginTrust(t *testing.T) {
	if got := serverConfigFrom(map[string]string{}).PluginTrust; got != "packaged" {
		t.Errorf("default PluginTrust = %q, want packaged", got)
	}
	for _, v := range []string{"packaged", "manual"} {
		if got := serverConfigFrom(map[string]string{"PLUGIN_TRUST": v}).PluginTrust; got != v {
			t.Errorf("PLUGIN_TRUST=%q: PluginTrust = %q, want %q", v, got, v)
		}
		if got, err := parsePluginTrust(v); err != nil || got != v {
			t.Errorf("parsePluginTrust(%q) = %q, %v; want %q, nil", v, got, err, v)
		}
	}
	if got := serverConfigFrom(map[string]string{"PLUGIN_TRUST": ""}).PluginTrust; got != "packaged" {
		t.Errorf("blank PLUGIN_TRUST = %q, want default packaged", got)
	}
	if got, err := parsePluginTrust("whatever"); err == nil {
		t.Errorf("parsePluginTrust(whatever) = %q, want refusal", got)
	} else if msg := err.Error(); !strings.Contains(msg, "packaged") || !strings.Contains(msg, "manual") {
		t.Errorf("refusal message = %q, want it to name both valid values", msg)
	}
}

// writeIni writes one ini layer under dir/configs.
func writeIni(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "configs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "configs", name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The environment never moves config: a stale shell export of
// DATABASE_URL (the old codegen-era .bashrc line that pointed the server
// at a dropped database) and PORT lose to the ini, for the server and the
// one-shot CLIs alike. Nil ini must behave like an empty one.
func TestServerConfigIgnoresEnv(t *testing.T) {
	dir := t.TempDir()
	writeIni(t, dir, "omni.ini", "PORT = 9090\nDATABASE_URL = postgres:///omni_ini\n")
	t.Chdir(dir)
	t.Setenv("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/codegen?sslmode=disable")
	t.Setenv("PORT", "7070")

	cfg := loadServerConfig()
	if cfg.Port != "9090" || cfg.DatabaseURL != "postgres:///omni_ini" {
		t.Errorf("cfg = %q/%q, want the ini's 9090 and postgres:///omni_ini", cfg.Port, cfg.DatabaseURL)
	}
	if got := resolveDatabaseURL(); got != "postgres:///omni_ini" {
		t.Errorf("resolveDatabaseURL = %q, want the ini value", got)
	}

	var nilIni map[string]string
	if cfg2 := serverConfigFrom(nilIni); cfg2.Port != "8080" || cfg2.DatabaseURL != devDatabaseURL {
		t.Errorf("nil ini defaults = %+v", cfg2)
	}
}

// Layers merge earliest-wins: the working directory's overlay (a
// project's own PORT/DATABASE_URL), then the checkout's overlay, the
// committed dev file, and the shipped base; --dev-* flags from the
// launcher apply last.
func TestServerIniFiles_Layers(t *testing.T) {
	repo := t.TempDir()
	project := t.TempDir()
	writeIni(t, repo, "omni.ini", "PORT = 8080\nDATABASE_URL = postgres:///base\nOMNI_SCHEMA_DIR = schema\nOAUTH_REDIRECT_BASE = https://codega.io\nMCI_CHAT_TIMEOUT_SECS = 1\n")
	writeIni(t, repo, "omni.dev.ini", "DATABASE_URL = postgres://postgres@localhost:5432/omni\nMCI_CHAT_TIMEOUT_SECS = 2\n")
	writeIni(t, repo, "omni.local.ini", "OAUTH_REDIRECT_BASE = http://localhost:8080\nDATABASE_URL = postgres://postgres@localhost:5432/mine\n")
	writeIni(t, project, "omni.local.ini", "PORT = 8081\nDATABASE_URL = postgres://postgres@localhost:5432/omni_codega\n")

	t.Chdir(repo)
	launch = devLaunch{}
	t.Cleanup(func() { launch = devLaunch{} })
	cfg := loadServerConfig()
	if cfg.DatabaseURL != "postgres://postgres@localhost:5432/mine" || cfg.OAuthRedirectBase != "http://localhost:8080" {
		t.Errorf("checkout overlay: db %q redirect %q", cfg.DatabaseURL, cfg.OAuthRedirectBase)
	}
	if cfg.MCIChatTimeoutSecs != 2 || cfg.Port != "8080" {
		t.Errorf("dev file then base: timeout %d port %q", cfg.MCIChatTimeoutSecs, cfg.Port)
	}

	t.Chdir(project)
	launch = devLaunch{RepoDir: repo, SchemaDir: filepath.Join(repo, "schema")}
	cfg = loadServerConfig()
	if cfg.DatabaseURL != "postgres://postgres@localhost:5432/omni_codega" || cfg.Port != "8081" {
		t.Errorf("project overlay: db %q port %q", cfg.DatabaseURL, cfg.Port)
	}
	if cfg.OAuthRedirectBase != "http://localhost:8080" || cfg.SchemaDir != filepath.Join(repo, "schema") {
		t.Errorf("checkout layers under a project: redirect %q schema %q", cfg.OAuthRedirectBase, cfg.SchemaDir)
	}
	launch.Port = "8090"
	if got := loadServerConfig().Port; got != "8090" {
		t.Errorf("--dev-port = %q, want it over the overlay", got)
	}
}

// Garbage ini values fall back to the hardcoded defaults (never zero,
// never unbounded) — same rule the old env parsing enforced.
func TestServerConfigGarbageIniFallsBack(t *testing.T) {
	ini := map[string]string{
		"MCI_CHAT_TIMEOUT_SECS": "banana",
		"AUDIT_RETENTION_YEARS": "999",
		"OMNI_BACKUP_MAX_AGE":   "not-a-duration",
		"OMNI_BACKUP_TIMEOUT":   "-5m",
	}
	cfg := serverConfigFrom(ini)
	if cfg.MCIChatTimeoutSecs != 600 {
		t.Errorf("MCIChatTimeoutSecs = %d, want fallback 600", cfg.MCIChatTimeoutSecs)
	}
	if cfg.AuditRetentionYears != 7 {
		t.Errorf("AuditRetentionYears = %d, want fallback 7", cfg.AuditRetentionYears)
	}
	if cfg.BackupMaxAge != 15*time.Minute {
		t.Errorf("BackupMaxAge = %v, want fallback 15m", cfg.BackupMaxAge)
	}
	if cfg.BackupTimeout != 10*time.Minute {
		t.Errorf("BackupTimeout = %v, want fallback 10m", cfg.BackupTimeout)
	}
	// Non-"off" flag values (including empty) leave the feature enabled.
	for _, v := range []string{"", "on", "ON", "off "} {
		c := serverConfigFrom(map[string]string{"SCHEMA_ENDPOINTS": v})
		if v == "off " {
			// Trimmed "off" still disables.
			if c.SchemaEndpointsEnabled {
				t.Errorf("SCHEMA_ENDPOINTS=%q: want disabled", v)
			}
			continue
		}
		if !c.SchemaEndpointsEnabled {
			t.Errorf("SCHEMA_ENDPOINTS=%q: want enabled", v)
		}
	}
}

// backupPolicy carries the ini values through to the pre-migration caller.
func TestServerConfigBackupPolicy(t *testing.T) {
	cfg := serverConfigFrom(map[string]string{
		"OMNI_BACKUP_SOCK":    "/tmp/b.sock",
		"OMNI_BACKUP_STATE":   "/tmp/b.json",
		"OMNI_BACKUP_MAX_AGE": "5m",
		"OMNI_BACKUP_TIMEOUT": "2m",
	})
	p := cfg.backupPolicy()
	if p.SockPath != "/tmp/b.sock" || p.StatePath != "/tmp/b.json" {
		t.Errorf("sock/state = %q/%q", p.SockPath, p.StatePath)
	}
	if p.MaxAge != 5*time.Minute || p.Timeout != 2*time.Minute {
		t.Errorf("maxage/timeout = %v/%v", p.MaxAge, p.Timeout)
	}
}

// CertbotEmail loads from CERTBOT_EMAIL, defaulting to admin@codega.io.
func TestServerConfigCertbotEmail(t *testing.T) {
	if got := serverConfigFrom(map[string]string{}).CertbotEmail; got != "admin@codega.io" {
		t.Errorf("default CertbotEmail = %q, want admin@codega.io", got)
	}
	if got := serverConfigFrom(map[string]string{"CERTBOT_EMAIL": "ops@example.test"}).CertbotEmail; got != "ops@example.test" {
		t.Errorf("CertbotEmail = %q, want ops@example.test", got)
	}
	// Blank selects the default.
	if got := serverConfigFrom(map[string]string{"CERTBOT_EMAIL": ""}).CertbotEmail; got != "admin@codega.io" {
		t.Errorf("blank CertbotEmail = %q, want default admin@codega.io", got)
	}
}

// domain parses the OAuth redirect base hostname, falling back to codega.io.
func TestServerConfigDomain(t *testing.T) {
	for _, tc := range []struct {
		base string
		want string
	}{
		{"https://codega.io", "codega.io"},
		{"https://acme.codega.io", "acme.codega.io"},
		{"https://codega.io/", "codega.io"},
		{"http://localhost:8080", "localhost"},
		{"", "codega.io"},
		{"::not-a-url::", "codega.io"},
	} {
		cfg := serverConfigFrom(map[string]string{"OAUTH_REDIRECT_BASE": tc.base})
		// Empty ini value leaves the default; domain() still parses it.
		if tc.base == "" {
			cfg = serverConfigFrom(map[string]string{})
			cfg.OAuthRedirectBase = ""
		}
		if got := cfg.domain(); got != tc.want {
			t.Errorf("base %q: domain = %q, want %q", tc.base, got, tc.want)
		}
	}
}

// The committed dev layer over the shipped prod file selects dev defaults.
func TestServerConfigDevMerge(t *testing.T) {
	ini := inischema.ReadConfigMerged(
		"../../configs/omni.dev.ini",
		"../../configs/omni.ini",
	)
	cfg := serverConfigFrom(ini)
	if cfg.DatabaseURL != devDatabaseURL {
		t.Errorf("DatabaseURL = %q, want dev default %q", cfg.DatabaseURL, devDatabaseURL)
	}
	if cfg.SchemaDir != "schema" {
		t.Errorf("SchemaDir = %q, want schema", cfg.SchemaDir)
	}
	if cfg.WebappDir != "" {
		t.Errorf("WebappDir = %q, want empty", cfg.WebappDir)
	}
	if cfg.AppsDir != "" {
		t.Errorf("AppsDir = %q, want empty (dev default: publishing off)", cfg.AppsDir)
	}
	if cfg.TLSCertFile != "" || cfg.TLSKeyFile != "" || cfg.HTTPSPort != "" {
		t.Errorf("TLS trio = %q/%q/%q, want all empty", cfg.TLSCertFile, cfg.TLSKeyFile, cfg.HTTPSPort)
	}
	if cfg.OAuthRedirectBase != "http://localhost:8080" {
		t.Errorf("OAuthRedirectBase = %q, want http://localhost:8080", cfg.OAuthRedirectBase)
	}
	if cfg.OAuthAllowedRedirects != "" {
		t.Errorf("OAuthAllowedRedirects = %q, want empty", cfg.OAuthAllowedRedirects)
	}
	if cfg.CertbotEmail != "admin@codega.io" {
		t.Errorf("CertbotEmail = %q, want admin@codega.io", cfg.CertbotEmail)
	}
	if cfg.Port != "8080" {
		t.Errorf("Port = %q, want 8080", cfg.Port)
	}
}

// TestServerConfigDevSiblingPlugins: the default covers ../mci (shipped
// commented in configs/omni.ini, so the merged dev layers keep it), and the
// ini key replaces it with a comma-separated list.
func TestServerConfigDevSiblingPlugins(t *testing.T) {
	merged := serverConfigFrom(inischema.ReadConfigMerged("../../configs/omni.dev.ini", "../../configs/omni.ini"))
	if got := strings.Join(merged.DevSiblingPlugins, ","); got != "../mci" {
		t.Errorf("default DevSiblingPlugins = %q, want ../mci", got)
	}
	cfg := serverConfigFrom(map[string]string{"OMNI_DEV_SIBLING_PLUGINS": " ../mci , /opt/src/extra ,"})
	if got := strings.Join(cfg.DevSiblingPlugins, "|"); got != "../mci|/opt/src/extra" {
		t.Errorf("DevSiblingPlugins = %q, want ../mci|/opt/src/extra", got)
	}
}

// Every key serverConfigFrom reads must be declared in the shipped
// configs/omni.ini, or loadServerConfig reports it as a typo.
func TestServerConfigKeysAreDeclared(t *testing.T) {
	src, err := os.ReadFile("serverconfig.go")
	if err != nil {
		t.Fatal(err)
	}
	fields, err := inischema.ParseIniSchema("../../configs/omni.ini")
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]bool{}
	for _, f := range fields {
		declared[f.Name] = true
	}
	re := regexp.MustCompile(`ini\["([A-Z0-9_]+)"\]`)
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		if seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		if !declared[m[1]] {
			t.Errorf("serverConfigFrom reads %q but configs/omni.ini does not declare it", m[1])
		}
	}
	if len(seen) == 0 {
		t.Fatal("no ini keys found in serverconfig.go")
	}
}

func TestPluginPermissionsRecordIsAccepted(t *testing.T) {
	fields, err := inischema.ParseIniSchema("../../configs/omni.ini")
	if err != nil {
		t.Fatal(err)
	}
	if w := inischema.CheckPairs(map[string]string{"PLUGIN_PERMISSIONS": "record"}, fields); len(w) != 0 {
		t.Errorf("unexpected warnings: %v", w)
	}
}

func TestServerConfigQueryReplyLimit(t *testing.T) {
	cases := []struct {
		name string
		ini  map[string]string
		want int
	}{
		{"empty map", map[string]string{}, 8388608},
		{`QUERY_REPLY_LIMIT="1000"`, map[string]string{"QUERY_REPLY_LIMIT": "1000"}, 1000},
		{`QUERY_REPLY_LIMIT="x"`, map[string]string{"QUERY_REPLY_LIMIT": "x"}, 8388608},
		{`QUERY_REPLY_LIMIT="0"`, map[string]string{"QUERY_REPLY_LIMIT": "0"}, 8388608},
		{`QUERY_REPLY_LIMIT="-5"`, map[string]string{"QUERY_REPLY_LIMIT": "-5"}, 8388608},
	}
	for _, tc := range cases {
		if got := serverConfigFrom(tc.ini).QueryReplyLimit; got != tc.want {
			t.Errorf("%s: QueryReplyLimit = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// B2_BUCKET and B2_REGION are read from the ini, blank by default: a dev
// checkout (omni.ini, omni.dev.ini) must keep using the schema's own bucket.
func TestServerConfigB2Override(t *testing.T) {
	cfg := serverConfigFrom(map[string]string{"B2_BUCKET": " newfiles ", "B2_REGION": "us-west-004"})
	if cfg.B2Bucket != "newfiles" || cfg.B2Region != "us-west-004" {
		t.Errorf("bucket/region = %q/%q", cfg.B2Bucket, cfg.B2Region)
	}
	if cfg := serverConfigFrom(map[string]string{}); cfg.B2Bucket != "" || cfg.B2Region != "" {
		t.Errorf("unset keys must stay blank, got %q/%q", cfg.B2Bucket, cfg.B2Region)
	}
}

func TestShippedIniLeavesTheSchemaBucketAlone(t *testing.T) {
	for _, files := range [][]string{
		{"../../configs/omni.ini"},
		{"../../configs/omni.dev.ini", "../../configs/omni.ini"},
	} {
		cfg := serverConfigFrom(inischema.ReadConfigMerged(files...))
		if cfg.B2Bucket != "" || cfg.B2Region != "" {
			t.Errorf("%v: B2_BUCKET/B2_REGION = %q/%q; shipped config must leave the schema's storage alone", files, cfg.B2Bucket, cfg.B2Region)
		}
	}
}
