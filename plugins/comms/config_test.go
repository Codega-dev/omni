package main

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

// TestLoadSMTPConfig pins the startup gate: every configuration fault
// names the variable the operator must fix (the RunUnconfigured reason),
// and the happy path applies the documented defaults. Values arrive as
// the ini map; the password arrives separately from the environment.
func TestLoadSMTPConfig(t *testing.T) {
	for _, tc := range []struct {
		name     string
		values   map[string]string
		password string
		want     string // empty means configured
		check    func(t *testing.T, cfg smtpConfig)
	}{
		{"missing host", map[string]string{"COMMS_FROM_ADDRESS": "n@example.com"}, "", "COMMS_SMTP_HOST", nil},
		{"missing from", map[string]string{"COMMS_SMTP_HOST": "mail.example.com"}, "", "COMMS_FROM_ADDRESS", nil},
		{"bad from", map[string]string{"COMMS_SMTP_HOST": "h", "COMMS_FROM_ADDRESS": "not-an-address"}, "", "COMMS_FROM_ADDRESS", nil},
		{"bad port text", map[string]string{"COMMS_SMTP_HOST": "h", "COMMS_FROM_ADDRESS": "n@example.com", "COMMS_SMTP_PORT": "abc"}, "", "COMMS_SMTP_PORT", nil},
		{"bad port range", map[string]string{"COMMS_SMTP_HOST": "h", "COMMS_FROM_ADDRESS": "n@example.com", "COMMS_SMTP_PORT": "99999"}, "", "COMMS_SMTP_PORT", nil},
		{"bad cap", map[string]string{"COMMS_SMTP_HOST": "h", "COMMS_FROM_ADDRESS": "n@example.com", "COMMS_MAX_RECIPIENTS": "0"}, "", "COMMS_MAX_RECIPIENTS", nil},
		{"bad bool", map[string]string{"COMMS_SMTP_HOST": "h", "COMMS_FROM_ADDRESS": "n@example.com", "COMMS_USE_STARTTLS": "maybe"}, "", "COMMS_USE_STARTTLS", nil},
		{
			"defaults", map[string]string{"COMMS_SMTP_HOST": "h", "COMMS_FROM_ADDRESS": "n@example.com"}, "", "",
			func(t *testing.T, cfg smtpConfig) {
				if cfg.port != 587 || cfg.maxRecipients != 50 || !cfg.useStartTLS {
					t.Errorf("defaults = %+v, want port 587, cap 50, starttls", cfg)
				}
			},
		},
		{
			"custom", map[string]string{
				"COMMS_SMTP_HOST": "relay.example.com", "COMMS_SMTP_PORT": "465",
				"COMMS_SMTP_USERNAME": "u",
				"COMMS_FROM_ADDRESS":  "n@example.com", "COMMS_FROM_NAME": "N",
				"COMMS_MAX_RECIPIENTS": "10", "COMMS_USE_STARTTLS": "false",
			}, "p", "",
			func(t *testing.T, cfg smtpConfig) {
				if cfg.host != "relay.example.com" || cfg.port != 465 ||
					cfg.username != "u" || cfg.password != "p" ||
					cfg.fromName != "N" || cfg.maxRecipients != 10 || cfg.useStartTLS {
					t.Errorf("custom = %+v, want the set values", cfg)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, reason := loadSMTPConfig(tc.values, tc.password)
			if tc.want == "" {
				if reason != "" {
					t.Fatalf("loadSMTPConfig reported %q for a valid config", reason)
				}
				if tc.check != nil {
					tc.check(t, cfg)
				}
				return
			}
			if !strings.Contains(reason, tc.want) {
				t.Errorf("reason %q does not name %q", reason, tc.want)
			}
		})
	}
}

// TestLoadCommsConfigFrom_IniAuthoritative pins the separation rule: the
// ini map wins for every non-secret key (environment values are ignored),
// while the four secrets arrive only via the secrets map and never from
// the ini file.
func TestLoadCommsConfigFrom_IniAuthoritative(t *testing.T) {
	t.Setenv("COMMS_SMTP_HOST", "env.example.com")
	t.Setenv("COMMS_SMTP_PASSWORD", "env-value")

	values := map[string]string{
		"COMMS_SMTP_HOST":    "ini.example.com",
		"COMMS_FROM_ADDRESS": "n@example.com",
		// A secret smuggled into the ini file must not leak into the config.
		"COMMS_IMAP_PASSWORD": "ini-secret",
	}
	secrets := map[string]string{"COMMS_SMTP_PASSWORD": "file-secret"}

	cfg, reason := loadCommsConfigFrom(values, secrets)
	if reason != "" {
		t.Fatalf("loadCommsConfigFrom reported %q for a valid config", reason)
	}
	if cfg.SMTPHost != "ini.example.com" {
		t.Errorf("SMTPHost = %q, want ini value (env must be ignored)", cfg.SMTPHost)
	}
	if cfg.SMTPPassword != "file-secret" {
		t.Errorf("SMTPPassword = %q, want the secrets-map value", cfg.SMTPPassword)
	}
	if cfg.IMAPPassword != "" {
		t.Errorf("IMAPPassword = %q, want empty (ini must never supply secrets)", cfg.IMAPPassword)
	}
	if cfg.Endpoint != defaultEndpoint {
		t.Errorf("Endpoint = %q, want default %q", cfg.Endpoint, defaultEndpoint)
	}
	if cfg.IMAPPort != 993 || cfg.IMAPMailbox != "INBOX" || cfg.InboxPollSecs != 60 {
		t.Errorf("inbox defaults = %+v, want 993/INBOX/60", cfg)
	}
}

// TestDeclareValues_MatchIniSchema keeps the three surfaces in sync: the
// ini file, the Config struct (via declareValues), and the served schema.
// A values key with no schema field would fail validation on set; a
// schema field with no values entry would show the schema default instead
// of what the plugin runs with. Either drift fails here, not silently in
// prod.
func TestDeclareValues_MatchIniSchema(t *testing.T) {
	fields, err := configSchema()
	if err != nil {
		t.Fatalf("configSchema: %v", err)
	}
	schema := map[string]plugin.ConfigField{}
	for _, f := range fields {
		if _, dup := schema[f.Name]; dup {
			t.Errorf("duplicate schema field %q", f.Name)
		}
		schema[f.Name] = f
	}
	values := map[string]string{
		"COMMS_SMTP_HOST":    "mail.example.com",
		"COMMS_FROM_ADDRESS": "comms@example.com",
	}
	secrets := map[string]string{"COMMS_SMTP_PASSWORD": "secret"}
	cfg, reason := loadCommsConfigFrom(values, secrets)
	if reason != "" {
		t.Fatalf("loadCommsConfigFrom reported %q for a valid config", reason)
	}
	for key := range declareValues(cfg) {
		if _, ok := schema[key]; !ok {
			t.Errorf("values key %q names no schema field (sets would fail validation)", key)
		}
	}
	for name, f := range schema {
		if f.Type == plugin.ConfigSecret {
			continue
		}
		if _, ok := declareValues(cfg)[name]; !ok {
			t.Errorf("schema field %q has no values entry (the form would show the default, not the running value)", name)
		}
	}
}

// TestDeclareConfig_RegistersConfigHandlers proves the schema this plugin
// declares is what the plugins page renders: after DeclareConfig, a Run
// wires the conventional comms.config.describe / comms.config.set
// handlers, so the form appears with zero garnish changes. The Run uses
// an already-cancelled context — nothing dials, nothing leaves the
// process.
func TestDeclareConfig_RegistersConfigHandlers(t *testing.T) {
	values := map[string]string{
		"COMMS_SMTP_HOST":    "mail.example.com",
		"COMMS_FROM_ADDRESS": "comms@example.com",
	}
	secrets := map[string]string{"COMMS_SMTP_PASSWORD": "secret"}
	cfg, reason := loadCommsConfigFrom(values, secrets)
	if reason != "" {
		t.Fatalf("loadCommsConfigFrom reported %q for a valid config", reason)
	}

	p, err := plugin.New(plugin.Credentials{Endpoint: "http://localhost:8080/query", APIKey: "test"})
	if err != nil {
		t.Fatalf("plugin.New: %v", err)
	}
	p.Name = "comms"
	p.HandlerMode = plugin.ModeLoadBalance
	declareConfig(p, cfg)
	// Mirror main.go: the send handler plus the conventional config pair.
	smtp, reason := loadSMTPConfig(values, cfg.SMTPPassword)
	if reason != "" {
		t.Fatalf("loadSMTPConfig reported %q for a valid config", reason)
	}
	srv := newServer(&fakeSender{}, smtp.fromAddr, smtp.fromName, smtp.maxRecipients)
	p.Handle("comms.send", srv.send)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.Run(ctx); err != context.Canceled {
		t.Fatalf("Run with cancelled context = %v, want context.Canceled", err)
	}
	// comms.send plus the conventional handlers for the configuration and the log.
	if n := p.HandlerCount(); n != 4 {
		t.Errorf("HandlerCount = %d, want 4 (comms.send, config describe/set, logs.read)", n)
	}
}

// TestLoadCommsConfigAt_SecretsFileNotEnvironment pins that each of the four
// comms secrets comes from the plugin's secrets file: the same names set
// only in the environment change nothing, and the file value is used.
func TestLoadCommsConfigAt_SecretsFileNotEnvironment(t *testing.T) {
	dir := t.TempDir()
	ini := filepath.Join(dir, "comms-plugin.ini")
	if err := os.WriteFile(ini, []byte("COMMS_SMTP_HOST = h\nCOMMS_FROM_ADDRESS = n@example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	names := []string{"COMMS_SMTP_PASSWORD", "COMMS_IMAP_PASSWORD", "COMMS_TWILIO_TOKEN", "COMMS_WHATSAPP_TOKEN"}
	get := func(c Config) []string {
		return []string{c.SMTPPassword, c.IMAPPassword, c.TwilioToken, c.WhatsAppToken}
	}

	for _, n := range names {
		t.Setenv(n, "from-env")
	}
	missing := filepath.Join(dir, "absent.secrets")
	cfg, _, _, reason := loadCommsConfigAt([]string{ini}, []string{missing})
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	for i, v := range get(cfg) {
		if v != "" {
			t.Errorf("%s = %q with no secrets file; the environment must be ignored", names[i], v)
		}
	}

	secrets := filepath.Join(dir, "comms-plugin.secrets")
	body := ""
	for _, n := range names {
		body += n + " = file-" + n + "\n"
	}
	if err := os.WriteFile(secrets, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _, gotSecrets, reason := loadCommsConfigAt([]string{ini}, []string{missing, secrets})
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	for i, v := range get(cfg) {
		if want := "file-" + names[i]; v != want {
			t.Errorf("%s = %q, want %q from the secrets file", names[i], v, want)
		}
	}
	if gotSecrets["COMMS_SMTP_PASSWORD"] == "" {
		t.Error("the secrets map is not returned for the enrol token")
	}
}

// TestConfigGo_EveryCommsKeyIsASchemaField fails naming each COMMS_ string
// literal in config.go that is not a field of configSchema(): a setting the
// code reads but the ini does not declare.
func TestConfigGo_EveryCommsKeyIsASchemaField(t *testing.T) {
	src, err := os.ReadFile("config.go")
	if err != nil {
		t.Fatalf("read config.go: %v", err)
	}
	fields, err := configSchema()
	if err != nil {
		t.Fatalf("configSchema: %v", err)
	}
	schema := map[string]bool{}
	for _, f := range fields {
		schema[f.Name] = true
	}
	seen := map[string]bool{}
	for _, m := range regexp.MustCompile(`"(COMMS_[A-Z0-9_]+)"`).FindAllStringSubmatch(string(src), -1) {
		key := m[1]
		if seen[key] {
			continue
		}
		seen[key] = true
		if !schema[key] {
			t.Errorf("config.go reads %q but it is not a field of configSchema(); declare it in configs/comms-plugin.ini", key)
		}
	}
	if len(seen) == 0 {
		t.Fatal("found no COMMS_ literals in config.go; the check is not looking at anything")
	}
}
