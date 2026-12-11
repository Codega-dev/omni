package main

import (
	"strconv"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// Defaults for the auth plugin. The plugin is useful with zero secrets:
// OIDC/email drivers activate from non-secret ini values plus per-driver
// secrets (client secrets, AD bind password) that arrive through the
// plugin's secrets file. With no connection enabled the plugin registers as
// needs-configuration instead of crash-looping.
const (
	defaultEndpoint    = "http://localhost:8080/query"
	defaultDrivers     = "oidc,email"
	defaultOTPTTL      = 10 * time.Minute
	defaultSecondTTL   = 5 * time.Minute
	defaultOTPLength   = 6
	defaultMaxAttempts = 5
)

// authConfigProd is the RPM-installed file. authOverlayPaths are the
// per-dev GUI-save targets (gitignored *.local.ini, one spelling per
// plausible CWD): saves in dev land here, never in the checked-in file
// below. authBasePaths are the shipped read-only sources the schema
// derives from. Production first, then the repo fallback for dev; the
// second entries cover `go run .` from inside plugins/auth. There is no
// committed dev file (search shape): the shipped base carries no active
// prod-only value — every active key is localhost-safe — so nothing
// needs dev blanking.
const authConfigProd = "/etc/omni/auth-plugin.ini"

// repoAnchor is the omni checkout the dev supervisor built this plugin from,
// parsed from --repo-dir in main (empty in production and in single-project
// dev). A `dev --all` project server runs its plugins in the project's own
// directory, where the relative configs/ paths below do not exist; without
// the anchor the shipped ini is never found and the plugin exits on "no
// schema file".
var repoAnchor string

// authOverlays puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never authOverlayPaths directly.
func authOverlays() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "auth-plugin.local.ini"), authOverlayPaths...)
}

// authBases puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never authBasePaths directly.
func authBases() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "auth-plugin.ini"), authBasePaths...)
}

var authOverlayPaths = []string{
	"configs/auth-plugin.local.ini",
	"../../configs/auth-plugin.local.ini",
}

var authBasePaths = []string{
	"configs/auth-plugin.ini",
	"../../configs/auth-plugin.ini",
}

// Config is the validated runtime configuration.
//
// Separation rule: every field except ADBindPassword and the OIDC client
// secrets comes from the config file (or a hardcoded default) — never from
// the environment. ADBindPassword comes from the plugin's secrets file
// (/etc/omni/auth-plugin.secrets, 0600; configs/auth-plugin.secrets in
// dev) and never from the ini file. Per-provider OIDC client secrets
// (AUTH_OIDC_<NAME>_SECRET) come from the same file; their names are
// dynamic per connection row, so they cannot be schema fields —
// oidcClientSecret reads them at driver build, and the ini stays
// secret-free.
type Config struct {
	Endpoint string

	// Enabled drivers, comma-separated subset of: oidc,email.
	// Stub families (ad,local,totp,webauthn,saml) are never enabled by
	// this field until their phase lands — see stubs.go.
	Drivers string

	// OIDC providers as JSON: [{name,issuer_url,client_id}], e.g.
	// [{"name":"google","issuer_url":"https://accounts.google.com","client_id":"…"}].
	// Client secrets arrive as AUTH_OIDC_<NAME>_SECRET in the secrets file.
	OIDCProvidersRaw string

	// Email OTP driver.
	OTP TTLConfig

	// Active Directory stub (Phase 4): URL/baseDN/binds declared so the
	// login page can render "contact admin", but the driver refuses starts.
	ADURL          string
	ADBaseDN       string
	ADBindDN       string
	ADBindPassword string

	// oidcSecrets holds the AUTH_OIDC_<NAME>_SECRET pairs of the secrets
	// file, read by oidcClientSecret.
	oidcSecrets map[string]string
}

// TTLConfig groups the email-OTP knobs.
type TTLConfig struct {
	TTL         time.Duration
	SecondTTL   time.Duration
	Length      int
	MaxAttempts int
}

// loadAuthConfig reads the config files, applies dev defaults, and
// overlays the secrets from the plugin's secrets file. A non-empty return
// reason names the configuration fault the operator must fix; the caller
// reports it via RunUnconfigured instead of exiting — a missing value never
// fixes itself, so it belongs on the registration row, not in a crash loop.
// The secrets map is returned too, for the enrol token.
func loadAuthConfig() (Config, map[string]string, string) {
	files := plugin.ResolveIniFiles(authConfigProd, authOverlays(), nil, authBases())
	return loadAuthConfigAt(files.Read, plugin.SecretsPaths("auth-plugin", repoAnchor))
}

// loadAuthConfigAt is loadAuthConfig over explicit file lists: iniPaths
// merge (earlier wins), secretPaths contribute their first existing file.
func loadAuthConfigAt(iniPaths, secretPaths []string) (Config, map[string]string, string) {
	values := plugin.ReadConfigMerged(iniPaths...)
	secrets := plugin.ReadSecrets(secretPaths...)
	cfg, reason := loadAuthConfigFrom(values, secrets)
	return cfg, secrets, reason
}

// loadAuthConfigFrom is the pure core of loadAuthConfig: values holds
// the ini pairs, secrets the pairs of the secrets file. A secret present
// in values is ignored — secrets never come from the ini file. Exported
// only for tests.
func loadAuthConfigFrom(values map[string]string, secrets map[string]string) (Config, string) {
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}

	endpoint := get("OMNI_ENDPOINT")
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	cfg := Config{
		Endpoint:         endpoint,
		Drivers:          strings.ToLower(get("AUTH_DRIVERS")),
		OIDCProvidersRaw: get("AUTH_OIDC_PROVIDERS"),
		ADURL:            get("AUTH_AD_URL"),
		ADBaseDN:         get("AUTH_AD_BASE_DN"),
		ADBindDN:         get("AUTH_AD_BIND_DN"),
		ADBindPassword:   strings.TrimSpace(secrets["AUTH_AD_BIND_PASSWORD"]),
		oidcSecrets:      oidcSecretPairs(secrets),
		OTP: TTLConfig{
			TTL:         defaultOTPTTL,
			SecondTTL:   defaultSecondTTL,
			Length:      defaultOTPLength,
			MaxAttempts: defaultMaxAttempts,
		},
	}
	if cfg.Drivers == "" {
		cfg.Drivers = defaultDrivers
	}
	if raw := get("AUTH_OTP_TTL"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 || d > 30*time.Minute {
			return Config{Endpoint: endpoint}, "AUTH_OTP_TTL must be a positive Go duration <= 30m (e.g. 10m)"
		}
		cfg.OTP.TTL = d
	}
	if raw := get("AUTH_OTP_LENGTH"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 6 || n > 8 {
			return Config{Endpoint: endpoint}, "AUTH_OTP_LENGTH must be 6, 7, or 8"
		}
		cfg.OTP.Length = n
	}
	if raw := get("AUTH_OTP_MAX_ATTEMPTS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 10 {
			return Config{Endpoint: endpoint}, "AUTH_OTP_MAX_ATTEMPTS must be 1..10"
		}
		cfg.OTP.MaxAttempts = n
	}
	return cfg, ""
}

// enabledDrivers reports which real drivers this config activates.
// Stub families are never enabled here — their constructors refuse.
func (c Config) enabledDrivers() map[string]bool {
	out := map[string]bool{}
	for _, d := range strings.Split(c.Drivers, ",") {
		if d = strings.TrimSpace(d); d != "" {
			out[d] = true
		}
	}
	return out
}

// oidcSecretPairs picks the AUTH_OIDC_<NAME>_SECRET pairs out of the
// secrets file, trimmed.
func oidcSecretPairs(secrets map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range secrets {
		if strings.HasPrefix(k, "AUTH_OIDC_") && strings.HasSuffix(k, "_SECRET") {
			out[k] = strings.TrimSpace(v)
		}
	}
	return out
}

// oidcClientSecret returns one provider's client secret from the secrets
// file. The names are dynamic per connection row, so they cannot be schema
// fields — this stays a narrow lookup at driver build, never a tunable.
func (c Config) oidcClientSecret(name string) string {
	key := "AUTH_OIDC_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_SECRET"
	return c.oidcSecrets[key]
}

// declareConfig announces the values this plugin owns so the plugins
// page renders them as a form. The non-secret schema derives from the
// shipped ini file (plugin.ParseIniSchema) — names, hints, types, and
// defaults live in configs/auth-plugin.ini, so the form can never drift
// from the RPM; the AD bind secret joins it in code (secrets file only,
// never the ini). The plugin stays the authority: the schema and the redacted
// current values ride every registration frame, and the server only
// caches them. Values come from the loaded Config — never from os.Getenv
// for tunables — so the card shows what the plugin runs with. Accepted
// sets persist to the ini file (prod) or the dev overlay and need a
// restart (drivers build once at startup), so the UI offers Kill after
// saving.
func declareConfig(p *plugin.Plugin, cfg Config) error {
	files := plugin.ResolveIniFiles(authConfigProd, authOverlays(), nil, authBases())
	fields, err := configSchema()
	if err != nil {
		return err
	}
	p.DeclareConfig(
		fields,
		declareValues(cfg),
		files.Write,
		nil,
	)
	return nil
}

// configSchema derives the non-secret schema from the shipped ini plus
// the code-declared secret. Split from declareConfig so tests pin the
// schema and the values map against each other: a Config field without an
// ini entry (or vice versa) fails TestDeclareValues_MatchIniSchema instead
// of silently ignoring saves.
func configSchema() ([]plugin.ConfigField, error) {
	files := plugin.ResolveIniFiles(authConfigProd, authOverlays(), nil, authBases())
	return plugin.ParseIniSchema(files.Schema,
		plugin.WithRestartDefault(true),
		plugin.WithSecret(plugin.IniSecret{Name: "AUTH_AD_BIND_PASSWORD", Label: "AD bind password",
			Doc:             "Phase-4 stub: least-privilege service-account password. Never leaves the plugin process; secrets file only.",
			RestartRequired: true, After: "AUTH_AD_BIND_DN"}),
	)
}

// declareValues maps the running Config onto the schema's value wire form.
// Every key must name a schema field (sets validate against it); every
// non-secret schema field needs an entry here or the form shows the schema
// default instead of what the plugin runs with.
func declareValues(cfg Config) map[string]any {
	return map[string]any{
		"OMNI_ENDPOINT":         cfg.Endpoint,
		"AUTH_DRIVERS":          cfg.Drivers,
		"AUTH_OIDC_PROVIDERS":   cfg.OIDCProvidersRaw,
		"AUTH_OTP_TTL":          cfg.OTP.TTL.String(),
		"AUTH_OTP_LENGTH":       cfg.OTP.Length,
		"AUTH_OTP_MAX_ATTEMPTS": cfg.OTP.MaxAttempts,
		"AUTH_AD_URL":           cfg.ADURL,
		"AUTH_AD_BASE_DN":       cfg.ADBaseDN,
		"AUTH_AD_BIND_DN":       cfg.ADBindDN,
		"AUTH_AD_BIND_PASSWORD": cfg.ADBindPassword,
	}
}
