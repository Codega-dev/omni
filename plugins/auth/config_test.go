package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"example.com/omni/plugin"
)

func TestLoadConfigDefaults(t *testing.T) {
	cfg, reason := loadAuthConfigFrom(map[string]string{}, map[string]string{})
	if reason != "" {
		t.Fatalf("defaults must be valid: %s", reason)
	}
	if cfg.Endpoint == "" || cfg.Drivers == "" {
		t.Fatalf("defaults missing: %+v", cfg)
	}
	if cfg.OTP.Length != 6 || cfg.OTP.MaxAttempts != 5 {
		t.Fatalf("otp defaults: %+v", cfg.OTP)
	}
	if !cfg.enabledDrivers()["oidc"] || !cfg.enabledDrivers()["email"] {
		t.Fatalf("default drivers: %q", cfg.Drivers)
	}
	// Stub families are never enabled through config.
	for _, s := range []string{"ad", "local", "totp", "webauthn", "saml"} {
		if cfg.enabledDrivers()[s] {
			t.Fatalf("stub %q must not enable through defaults", s)
		}
	}
	_ = strings.TrimSpace // keep strings referenced if helpers change
}

func TestLoadConfigRejectsBadOTP(t *testing.T) {
	for _, kv := range []map[string]string{
		{"AUTH_OTP_TTL": "banana"},
		{"AUTH_OTP_TTL": "60m"},
		{"AUTH_OTP_LENGTH": "4"},
		{"AUTH_OTP_LENGTH": "10"},
		{"AUTH_OTP_MAX_ATTEMPTS": "0"},
		{"AUTH_OTP_MAX_ATTEMPTS": "99"},
	} {
		if _, reason := loadAuthConfigFrom(kv, map[string]string{}); reason == "" {
			t.Fatalf("%v must be rejected", kv)
		}
	}
}

func TestParseOIDCProviders(t *testing.T) {
	specs, err := parseOIDCProviders(`[{"name":"google","issuer_url":"https://accounts.google.com","client_id":"id"}]`)
	if err != nil || len(specs) != 1 || specs[0].Name != "google" {
		t.Fatalf("parse: %v %+v", err, specs)
	}
	if _, err := parseOIDCProviders(`[{"name":"x"}]`); err == nil {
		t.Fatal("incomplete entry must fail")
	}
	if _, err := parseOIDCProviders(`not json`); err == nil {
		t.Fatal("non-JSON must fail")
	}
	if specs, err := parseOIDCProviders(``); err != nil || len(specs) != 0 {
		t.Fatalf("empty must parse to none: %v %+v", err, specs)
	}
}

func TestRegistryListSorted(t *testing.T) {
	r := NewRegistry()
	r.Add("zeta-conn", newSAMLStub())
	r.Add("alpha-conn", newLocalStub())
	list := r.List()
	if len(list) != 2 {
		t.Fatalf("list length = %d", len(list))
	}
	// Sorted by the connections' reported names (saml < local is
	// wrong alphabetically - local < saml - so this pins real order).
	for i := 1; i < len(list); i++ {
		if list[i-1].Name > list[i].Name {
			t.Fatalf("list not name-sorted: %+v", list)
		}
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
	// AUTH_OTP_MAX_ATTEMPTS was ini-only under the hand-written list; the
	// derived schema serves it for the first time.
	if _, ok := schema["AUTH_OTP_MAX_ATTEMPTS"]; !ok {
		t.Error("schema field AUTH_OTP_MAX_ATTEMPTS missing (the ini declares it)")
	}
	cfg, reason := loadAuthConfigFrom(map[string]string{}, map[string]string{})
	if reason != "" {
		t.Fatalf("loadAuthConfigFrom reported %q for defaults", reason)
	}
	vals := declareValues(cfg)
	for key := range vals {
		if _, ok := schema[key]; !ok {
			t.Errorf("values key %q names no schema field (sets would fail validation)", key)
		}
	}
	for name, f := range schema {
		if f.Type == plugin.ConfigSecret {
			continue
		}
		if _, ok := vals[name]; !ok {
			t.Errorf("schema field %q has no values entry (the form would show the default, not the running value)", name)
		}
	}
}

// TestConfigSchema_ResolvesViaRepoDir replays the multi-project dev
// failure: a server CWD with no ini files (e.g. a designer checkout
// under dev --all) must still resolve the shipped schema through
// --repo-dir instead of failing with "all candidates missing".
func TestConfigSchema_ResolvesViaRepoDir(t *testing.T) {
	// The supervisor always exports --repo-dir absolute (its own
	// working directory); the module layout pins the checkout two up.
	// Resolve before Chdir — after it, relative paths leave the repo.
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	setRepoAnchor(t, root)
	fields, err := configSchema()
	if err != nil {
		t.Fatalf("configSchema with --repo-dir: %v", err)
	}
	if len(fields) == 0 {
		t.Fatal("configSchema resolved no fields")
	}
}

// setRepoAnchor stands in for main's --repo-dir parse for one test.
func setRepoAnchor(t *testing.T, dir string) {
	t.Helper()
	old := repoAnchor
	repoAnchor = dir
	t.Cleanup(func() { repoAnchor = old })
}

// TestEnvDoesNotMoveTunables guards the no-config-in-env rule: tunables
// come from the ini map (or code defaults), never from the environment.
// Secrets come from the secrets file, never the environment. Setting tunable env vars must change
// nothing about the loaded config.
func TestEnvDoesNotMoveTunables(t *testing.T) {
	t.Setenv("OMNI_ENDPOINT", "http://evil.example/query")
	t.Setenv("AUTH_DRIVERS", "saml")
	t.Setenv("AUTH_OTP_TTL", "1m")
	t.Setenv("AUTH_OTP_LENGTH", "8")
	t.Setenv("AUTH_OTP_MAX_ATTEMPTS", "1")
	t.Setenv("AUTH_OIDC_PROVIDERS", `[{"name":"x","issuer_url":"https://x.example","client_id":"x"}]`)
	t.Setenv("AUTH_AD_URL", "ldap://evil.example")

	cfg, _, reason := loadAuthConfig()
	if reason != "" {
		t.Fatalf("loadAuthConfig reported %q", reason)
	}
	if cfg.Endpoint == "http://evil.example/query" {
		t.Error("OMNI_ENDPOINT moved by env; tunables come from the ini file")
	}
	if cfg.Drivers == "saml" {
		t.Error("AUTH_DRIVERS moved by env; stubs cannot be enabled from the environment")
	}
	if cfg.OTP.TTL == time.Minute || cfg.OTP.Length == 8 || cfg.OTP.MaxAttempts == 1 {
		t.Errorf("OTP tunables moved by env: %+v", cfg.OTP)
	}
	if cfg.OIDCProvidersRaw != "" {
		t.Error("AUTH_OIDC_PROVIDERS moved by env")
	}
	if cfg.ADURL != "" {
		t.Error("AUTH_AD_URL moved by env")
	}
}

// TestSecretsArriveViaSecretsMap proves the other half: the AD bind secret is
// honored from the secrets file and ignored when smuggled in ini values.
func TestSecretsArriveViaSecretsMap(t *testing.T) {
	cfg, _ := loadAuthConfigFrom(map[string]string{"AUTH_AD_BIND_PASSWORD": "smuggled"},
		map[string]string{"AUTH_AD_BIND_PASSWORD": "real"})
	if cfg.ADBindPassword != "real" {
		t.Errorf("ADBindPassword = %q, want the secrets-file value (ini-smuggled secrets are ignored)", cfg.ADBindPassword)
	}
	cfg, _ = loadAuthConfigFrom(map[string]string{}, map[string]string{})
	if cfg.ADBindPassword != "" {
		t.Errorf("ADBindPassword = %q, want empty when unset", cfg.ADBindPassword)
	}
}

// TestLoadAuthConfigAt_SecretsFileNotEnvironment pins that the AD bind
// password and the per-connection OIDC client secrets come from the
// plugin's secrets file: the same names set only in the environment change
// nothing, and the file value is used.
func TestLoadAuthConfigAt_SecretsFileNotEnvironment(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "absent.secrets")
	t.Setenv("AUTH_AD_BIND_PASSWORD", "from-env")
	t.Setenv("AUTH_OIDC_VAULT_SECRET", "from-env")

	cfg, _, reason := loadAuthConfigAt(nil, []string{missing})
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	if cfg.ADBindPassword != "" {
		t.Errorf("ADBindPassword = %q with no secrets file; the environment must be ignored", cfg.ADBindPassword)
	}
	if got := cfg.oidcClientSecret("vault"); got != "" {
		t.Errorf("oidcClientSecret = %q with no secrets file; the environment must be ignored", got)
	}

	secrets := filepath.Join(dir, "auth-plugin.secrets")
	body := "AUTH_AD_BIND_PASSWORD = file-ad\nAUTH_OIDC_VAULT_SECRET = file-vault\nAUTH_OIDC_MY_IDP_SECRET = file-idp\nOTHER = x\n"
	if err := os.WriteFile(secrets, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, gotSecrets, reason := loadAuthConfigAt(nil, []string{missing, secrets})
	if reason != "" {
		t.Fatalf("reason = %q", reason)
	}
	if cfg.ADBindPassword != "file-ad" {
		t.Errorf("ADBindPassword = %q, want the secrets-file value", cfg.ADBindPassword)
	}
	if got := cfg.oidcClientSecret("vault"); got != "file-vault" {
		t.Errorf("oidcClientSecret(vault) = %q, want the secrets-file value", got)
	}
	if got := cfg.oidcClientSecret("my-idp"); got != "file-idp" {
		t.Errorf("oidcClientSecret(my-idp) = %q, want the secrets-file value", got)
	}
	if gotSecrets["OTHER"] != "x" {
		t.Error("the secrets map is not returned for the enrol token")
	}
}
