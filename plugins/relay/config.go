package main

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// Defaults for the relay engine. Dispatches are I/O-bound HTTP waits, so
// the worker count stays small; the poll interval documents the granularity
// (~15s) and promises nothing about event-driven accuracy. The database
// URL defaults to a local dev database (same rule as the search plugin):
// production overrides it with the peer-auth URL from /etc/omni/relay-plugin.ini.
const (
	defaultWorkers      = 4
	defaultPollInterval = 15 * time.Second
	defaultRetention    = 30 * 24 * time.Hour
	defaultMaxAttempts  = 5

	defaultEndpoint    = "http://localhost:8080/query"
	defaultDatabaseURL = "postgres://postgres:postgres@localhost/omni_relay?sslmode=disable"
)

// relayConfigProd is the RPM-installed file. relayOverlayPaths are the
// per-dev GUI-save targets (gitignored *.local.ini, one spelling per
// plausible CWD): saves in dev land here, never in the checked-in files
// below. relayDevPaths is the committed dev layer (blanks where the code
// default rules); relayBasePaths are the shipped read-only sources the
// schema derives from. Production first, then the repo fallbacks for dev;
// the third entries cover `go run .` from inside plugins/relay.
const relayConfigProd = "/etc/omni/relay-plugin.ini"

// repoAnchor is the omni checkout the dev supervisor built this plugin from,
// parsed from --repo-dir in main (empty in production and in single-project
// dev). A `dev --all` project server runs its plugins in the project's own
// directory, where the relative configs/ paths below do not exist; without
// the anchor the shipped ini is never found and the plugin exits on "no
// schema file".
var repoAnchor string

// relayOverlays puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never relayOverlayPaths directly.
func relayOverlays() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "relay-plugin.local.ini"), relayOverlayPaths...)
}

// relayDevs puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never relayDevPaths directly.
func relayDevs() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "relay-plugin.dev.ini"), relayDevPaths...)
}

// relayBases puts the repo-anchored candidate first (see repoAnchor). Callers use
// this, never relayBasePaths directly.
func relayBases() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "relay-plugin.ini"), relayBasePaths...)
}

var relayOverlayPaths = []string{
	"configs/relay-plugin.local.ini",
	"../../configs/relay-plugin.local.ini",
}

var relayDevPaths = []string{
	"configs/relay-plugin.dev.ini",
	"../../configs/relay-plugin.dev.ini",
}

var relayBasePaths = []string{
	"configs/relay-plugin.ini",
	"../../configs/relay-plugin.ini",
}

// Config is the validated runtime configuration.
//
// Separation rule: every field comes from the config file (or a hardcoded
// default) — never from the environment. DatabaseURL carries no password
// in prod (peer auth); a passworded role's password is the PGPASSWORD
// secret, which pgx applies when the DSN omits one.
type Config struct {
	Endpoint      string
	DatabaseURL   string
	Workers       int
	PollInterval  time.Duration
	RetentionDays int
	MaxAttempts   int
	SchedulesRaw  string
	EventRulesRaw string
}

// loadRelayConfig reads the config file and applies dev defaults. A non-empty return reason
// names the configuration fault the operator must fix; the caller reports
// it via RunUnconfigured instead of exiting — a missing value never fixes
// itself, so it belongs on the registration row, not in a crash loop.
//
// project is the dev supervisor's project ("" outside `omni dev --all`); it
// shapes the default database name only (see loadRelayConfigFrom).
func loadRelayConfig(project string) (Config, string) {
	files := plugin.ResolveIniFiles(relayConfigProd, relayOverlays(), relayDevs(), relayBases())
	values := plugin.ReadConfigMerged(files.Read...)
	return loadRelayConfigFrom(values, project)
}

// loadRelayConfigFrom is the pure core of loadRelayConfig: values holds
// the ini pairs and project the dev supervisor's project name. Exported only
// for tests.
//
// **invariant:** RELAY_DATABASE_URL, when set, is used verbatim; only the
// default database is per project (omni_<project>_relay), so two servers'
// relay plugins never share jobs or schedules.
func loadRelayConfigFrom(values map[string]string, project string) (Config, string) {
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}

	dbURL := get("RELAY_DATABASE_URL")
	if dbURL == "" {
		dbURL = plugin.ProjectDatabaseURL(defaultDatabaseURL, project, "relay")
	}
	endpoint := get("OMNI_ENDPOINT")
	if endpoint == "" {
		endpoint = defaultEndpoint
	}

	workers := defaultWorkers
	if raw := get("RELAY_WORKERS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return Config{Endpoint: endpoint}, "RELAY_WORKERS must be a positive integer"
		}
		workers = n
	}
	interval := defaultPollInterval
	if raw := get("RELAY_POLL_INTERVAL"); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return Config{Endpoint: endpoint}, "RELAY_POLL_INTERVAL must be a positive Go duration (e.g. 15s)"
		}
		interval = d
	}
	retention := int(defaultRetention / (24 * time.Hour))
	if raw := get("RELAY_RETENTION_DAYS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return Config{Endpoint: endpoint}, "RELAY_RETENTION_DAYS must be a positive integer"
		}
		retention = n
	}
	maxAttempts := defaultMaxAttempts
	if raw := get("RELAY_MAX_ATTEMPTS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return Config{Endpoint: endpoint}, "RELAY_MAX_ATTEMPTS must be a positive integer"
		}
		maxAttempts = n
	}
	return Config{
		Endpoint:      endpoint,
		DatabaseURL:   dbURL,
		Workers:       workers,
		PollInterval:  interval,
		RetentionDays: retention,
		MaxAttempts:   maxAttempts,
		SchedulesRaw:  get("RELAY_SCHEDULES"),
		EventRulesRaw: get("RELAY_EVENT_RULES"),
	}, ""
}

// declareConfig announces the values this plugin owns so the plugins
// page renders them as a form. The non-secret schema derives from the
// shipped ini file (plugin.ParseIniSchema) — names, hints, types, and
// defaults live in configs/relay-plugin.ini, so the form can never drift
// from the RPM; the database URL joins it in code (env-only, never the
// ini when it carries a password). The plugin stays the authority: the
// schema and the redacted current values ride every registration frame,
// and the server only caches them. Values come from the loaded Config —
// never from os.Getenv for tunables — so the card shows what the plugin
// runs with. Accepted sets persist to the ini file (prod) or the dev
// overlay and need a restart, so the UI offers Kill after saving.
//
// RELAY_SCHEDULES and RELAY_EVENT_RULES ride the same form as JSON text:
// they were ini-only before (no hand schema entry), and deriving the
// schema exposes them to the page for the first time. They validate as
// strings on set; malformed JSON still fails at startup validation, where
// the reason lands on the registration row.
func declareConfig(p *plugin.Plugin, cfg Config) {
	files := plugin.ResolveIniFiles(relayConfigProd, relayOverlays(), relayDevs(), relayBases())
	fields, err := configSchema()
	if err != nil {
		log.Fatalf("relay plugin: config schema: %v", err)
	}
	p.DeclareConfig(
		fields,
		declareValues(cfg),
		files.Write,
		nil,
	)
}

// configSchema derives the non-secret schema from the shipped ini plus the
// code-declared database secret. Split from declareConfig so tests pin the
// schema and the values map against each other: a Config field without an
// ini entry (or vice versa) fails TestDeclareValues_MatchIniSchema instead
// of silently ignoring saves.
func configSchema() ([]plugin.ConfigField, error) {
	files := plugin.ResolveIniFiles(relayConfigProd, relayOverlays(), relayDevs(), relayBases())
	return plugin.ParseIniSchema(files.Schema,
		plugin.WithRestartDefault(true),
		plugin.WithSecret(plugin.IniSecret{Name: "RELAY_DATABASE_URL", Label: "Database URL",
			Doc:      "Postgres URL for relay's own tables (jobs, schedules). Never leaves the plugin process; inject via systemd drop-in or secrets env file, never the ini when it carries a password. The ini's peer-auth default carries no secret.",
			Required: true, RestartRequired: true, After: "OMNI_ENDPOINT"}),
	)
}

// declareValues maps the running Config onto the schema's value wire form.
// Every key must name a schema field (sets validate against it); every
// non-secret schema field needs an entry here or the form shows the schema
// default instead of what the plugin runs with.
func declareValues(cfg Config) map[string]any {
	return map[string]any{
		"OMNI_ENDPOINT":        cfg.Endpoint,
		"RELAY_DATABASE_URL":   cfg.DatabaseURL,
		"RELAY_WORKERS":        cfg.Workers,
		"RELAY_POLL_INTERVAL":  cfg.PollInterval.String(),
		"RELAY_RETENTION_DAYS": cfg.RetentionDays,
		"RELAY_MAX_ATTEMPTS":   cfg.MaxAttempts,
		"RELAY_SCHEDULES":      cfg.SchedulesRaw,
		"RELAY_EVENT_RULES":    cfg.EventRulesRaw,
	}
}

func configDescribe(cfg Config) string {
	return fmt.Sprintf("workers=%d poll=%s retention=%dd maxAttempts=%d",
		cfg.Workers, cfg.PollInterval, cfg.RetentionDays, cfg.MaxAttempts)
}
