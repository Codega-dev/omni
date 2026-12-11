package main

import (
	"strconv"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// Dev defaults when the ini file has no value for a key. Production values
// come from /etc/omni/search-plugin.ini (installed %config noreplace);
// in a repo checkout the fallback is configs/search-plugin.ini.
const (
	defaultEndpoint              = "http://localhost:8080/query"
	defaultDatabaseURL           = "postgres://postgres:postgres@localhost/omni_search?sslmode=disable"
	defaultEmbedEndpoint         = "http://localhost:11434"
	defaultEmbedModel            = "unclemusclez/jina-embeddings-v2-base-code"
	defaultEmbedIndexConcurrency = 2
	defaultLLMModel              = "claude-haiku-4-5-20251001"
	defaultCacheTTL              = 5 * time.Minute
	defaultCacheMax              = 200
)

// searchConfigProd is the RPM-installed file. searchOverlayPaths are the
// per-dev GUI-save targets (gitignored *.local.ini, one spelling per
// plausible CWD): saves in dev land here, never in the checked-in files
// below. searchDevPaths is the committed dev layer (blanks where the code
// default rules); searchBasePaths are the shipped read-only sources the
// schema derives from. Production first, then the repo fallbacks for dev;
// the third entries cover `go run .` from inside plugins/search.
const searchConfigProd = "/etc/omni/search-plugin.ini"

var searchOverlayPaths = []string{
	"configs/search-plugin.local.ini",
	"../../configs/search-plugin.local.ini",
}

// searchOverlays anchors the per-dev GUI-save targets the same way:
// without it a `dev --all` project server's plugin finds the dev and
// shipped layers but not the overlay, so GUI saves and local edits
// silently stop applying outside the checkout project.
func searchOverlays() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "search-plugin.local.ini"), searchOverlayPaths...)
}

var searchDevPaths = []string{
	"configs/search-plugin.dev.ini",
	"../../configs/search-plugin.dev.ini",
}

var searchBasePaths = []string{
	"configs/search-plugin.ini",
	"../../configs/search-plugin.ini",
}

// repoAnchor is the omni checkout the dev supervisor built this plugin
// from, parsed from --repo-dir in main (empty in production and in
// single-project dev).
var repoAnchor string

// projectName is the project the dev supervisor started this plugin for,
// parsed from --project in main (empty in production and in single-project
// dev). It shapes the default database name only.
var projectName string

// searchBases resolves the shipped-base candidates lazily: repoAnchor is
// parsed in main, after init. Callers use this, never searchBasePaths directly.
func searchBases() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "search-plugin.ini"), searchBasePaths...)
}

// searchDevs anchors the committed dev layer the same way: without it a
// `dev --all` project server's plugin finds the shipped base (prod's
// peer-auth database URL) but not the dev file that blanks it.
func searchDevs() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "search-plugin.dev.ini"), searchDevPaths...)
}

// Config is the validated runtime configuration.
//
// Separation rule: every field except LLMAPIKey comes from the config file
// (or a hardcoded default above) — never from the environment. LLMAPIKey
// comes only from LLM_API_KEY in the plugin's secrets file
// (/etc/omni/search-plugin.secrets, 0600; configs/search-plugin.secrets in
// dev). DatabaseURL carries no password in prod (peer auth); a passworded
// role's password is a secret, PGPASSWORD in the environment, which pgx
// applies when the DSN omits one.
type Config struct {
	Endpoint      string
	DatabaseURL   string
	EmbedModelDir string
	ORTLibPath    string
	SyncWorkers   int
	EmbedEndpoint string
	EmbedModel    string
	// EmbedIndexEndpoints are the remote embedders that take the indexing
	// backlog, one lane each; EmbedIndexConcurrency the parallel requests
	// per lane.
	EmbedIndexEndpoints   []string
	EmbedIndexConcurrency int
	LLMEndpoint           string
	LLMModel              string
	LLMAPIKey             string
	LLMInputPrice         float64
	LLMOutputPrice        float64
	CacheTTL              time.Duration
	CacheMax              int
	SourcesRaw            string
	KBRootsRaw            string
}

// loadSearchConfig reads the config file, applies dev defaults, and
// overlays the one secret from the secrets file. In prod the installed
// file is authoritative; in dev the committed dev file blanks the
// prod-only values (peer-auth DB URL, /var/lib and /usr/lib paths) so the
// localhost dev defaults below rule, and the per-dev overlay wins per key
// over both. The secrets map is returned too, for the enrol token.
func loadSearchConfig() (Config, map[string]string) {
	files := plugin.ResolveIniFiles(searchConfigProd, searchOverlays(), searchDevs(), searchBases())
	return loadSearchConfigAt(files.Read, plugin.SecretsPaths("search-plugin", repoAnchor), projectName)
}

// loadSearchConfigAt is loadSearchConfig over explicit file lists: iniPaths
// merge (earlier wins), secretPaths contribute their first existing file;
// project is the dev supervisor's project ("" outside `omni dev --all`).
func loadSearchConfigAt(iniPaths, secretPaths []string, project string) (Config, map[string]string) {
	values := plugin.ReadConfigMerged(iniPaths...)
	secrets := plugin.ReadSecrets(secretPaths...)
	return loadSearchConfigFrom(values, strings.TrimSpace(secrets["LLM_API_KEY"]), project), secrets
}

// loadSearchConfigFrom is the pure core of loadSearchConfig: values holds
// the ini pairs, llmKey the already-trimmed LLM_API_KEY secret, and project
// the dev supervisor's project name ("" outside `omni dev --all`).
// Exported only for tests (same pattern as relay's loadRelayConfigFrom).
//
// **invariant:** SEARCH_DATABASE_URL, when set, is used verbatim; only the
// default database is per project (omni_<project>_search), so two servers'
// search plugins never share tables.
func loadSearchConfigFrom(values map[string]string, llmKey, project string) Config {
	return Config{
		Endpoint:              valOr(values, "OMNI_ENDPOINT", defaultEndpoint),
		DatabaseURL:           valOr(values, "SEARCH_DATABASE_URL", plugin.ProjectDatabaseURL(defaultDatabaseURL, project, "search")),
		EmbedModelDir:         strings.TrimSpace(values["EMBED_MODEL_DIR"]),
		ORTLibPath:            strings.TrimSpace(values["ORT_LIB_PATH"]),
		SyncWorkers:           valInt(values, "SEARCH_SYNC_WORKERS", 0),
		EmbedEndpoint:         valOr(values, "EMBED_ENDPOINT", defaultEmbedEndpoint),
		EmbedModel:            valOr(values, "EMBED_MODEL", defaultEmbedModel),
		EmbedIndexEndpoints:   splitCSV(values["EMBED_INDEX_ENDPOINTS"]),
		EmbedIndexConcurrency: valInt(values, "EMBED_INDEX_CONCURRENCY", defaultEmbedIndexConcurrency),
		LLMEndpoint:           strings.TrimSpace(values["LLM_ENDPOINT"]),
		LLMModel:              valOr(values, "LLM_MODEL", defaultLLMModel),
		LLMAPIKey:             llmKey,
		LLMInputPrice:         valFloat(values, "LLM_INPUT_PRICE_PER_MILLION", 0),
		LLMOutputPrice:        valFloat(values, "LLM_OUTPUT_PRICE_PER_MILLION", 0),
		CacheTTL:              valDuration(values, "CACHE_QUERY_TTL", defaultCacheTTL),
		CacheMax:              valInt(values, "CACHE_QUERY_MAX", defaultCacheMax),
		SourcesRaw:            strings.TrimSpace(values["SEARCH_SOURCES"]),
		KBRootsRaw:            strings.TrimSpace(values["SEARCH_KB_ROOTS"]),
	}
}

// splitCSV splits a comma-separated ini value into trimmed, non-empty items.
func splitCSV(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// valOr returns the trimmed ini value for key, or fallback when unset.
func valOr(m map[string]string, key, fallback string) string {
	if v := strings.TrimSpace(m[key]); v != "" {
		return v
	}
	return fallback
}

// valInt returns the ini value parsed as an int, or fallback when unset,
// unparsable, or non-positive (same fallback rule the old envInt used).
func valInt(m map[string]string, key string, fallback int) int {
	if v := strings.TrimSpace(m[key]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

// valFloat returns the ini value parsed as a float, or fallback when unset,
// unparsable, or negative (same fallback rule the old envFloat used).
func valFloat(m map[string]string, key string, fallback float64) float64 {
	if v := strings.TrimSpace(m[key]); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			return f
		}
	}
	return fallback
}

// valDuration returns the ini value parsed as a Go duration, or fallback
// when unset, unparsable, or non-positive (same rule the old envDuration used).
func valDuration(m map[string]string, key string, fallback time.Duration) time.Duration {
	if v := strings.TrimSpace(m[key]); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

// declareConfig announces the values this plugin owns so the plugins
// page renders them as a form. The non-secret schema derives from the
// shipped ini file (plugin.ParseIniSchema) — names, hints, types, and
// defaults live in configs/search-plugin.ini, so the form can never drift
// from the RPM; the two secrets join it in code (never the ini; LLM_API_KEY
// comes from the secrets file). The plugin stays the authority: the schema and the redacted
// current values ride every registration frame, and the server only
// caches them. Values come from the loaded Config — never from os.Getenv
// for tunables — so the card shows what the plugin runs with. Accepted
// sets persist to the ini file (prod) or the dev overlay and need a
// restart (the index, embedder, and sources all open once at startup), so
// the UI offers Kill after saving.
func declareConfig(p *plugin.Plugin, cfg Config) error {
	files := plugin.ResolveIniFiles(searchConfigProd, searchOverlays(), searchDevs(), searchBases())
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

// configSchema derives the non-secret schema from the shipped ini plus the
// code-declared secrets. Split from declareConfig so tests pin the schema
// and the values map against each other: a Config field without an ini
// entry (or vice versa) fails TestDeclareValues_MatchIniSchema instead of
// silently ignoring saves.
func configSchema() ([]plugin.ConfigField, error) {
	files := plugin.ResolveIniFiles(searchConfigProd, searchOverlays(), searchDevs(), searchBases())
	return plugin.ParseIniSchema(files.Schema,
		plugin.WithRestartDefault(true),
		plugin.WithSecret(plugin.IniSecret{Name: "SEARCH_DATABASE_URL", Label: "Database URL",
			Doc:             "Postgres URL. Default postgres://postgres:postgres@localhost/omni_search?sslmode=disable. Never leaves the plugin process.",
			RestartRequired: true, Before: "EMBED_MODEL_DIR"}),
		plugin.WithSecret(plugin.IniSecret{Name: "LLM_API_KEY", Label: "LLM API key",
			Doc:             "Never leaves the plugin process.",
			RestartRequired: true, After: "LLM_MODEL"}),
	)
}

// declareValues maps the running Config onto the schema's value wire form.
// Every key must name a schema field (sets validate against it); every
// non-secret schema field needs an entry here or the form shows the schema
// default instead of what the plugin runs with.
func declareValues(cfg Config) map[string]any {
	return map[string]any{
		"OMNI_ENDPOINT":                cfg.Endpoint,
		"SEARCH_DATABASE_URL":          cfg.DatabaseURL,
		"EMBED_MODEL":                  cfg.EmbedModel,
		"EMBED_MODEL_DIR":              cfg.EmbedModelDir,
		"ORT_LIB_PATH":                 cfg.ORTLibPath,
		"SEARCH_SYNC_WORKERS":          cfg.SyncWorkers,
		"EMBED_ENDPOINT":               cfg.EmbedEndpoint,
		"EMBED_INDEX_ENDPOINTS":        strings.Join(cfg.EmbedIndexEndpoints, ","),
		"EMBED_INDEX_CONCURRENCY":      cfg.EmbedIndexConcurrency,
		"LLM_ENDPOINT":                 cfg.LLMEndpoint,
		"LLM_MODEL":                    cfg.LLMModel,
		"LLM_API_KEY":                  cfg.LLMAPIKey,
		"LLM_INPUT_PRICE_PER_MILLION":  cfg.LLMInputPrice,
		"LLM_OUTPUT_PRICE_PER_MILLION": cfg.LLMOutputPrice,
		"CACHE_QUERY_TTL":              cfg.CacheTTL.String(),
		"CACHE_QUERY_MAX":              cfg.CacheMax,
		"SEARCH_SOURCES":               cfg.SourcesRaw,
		"SEARCH_KB_ROOTS":              cfg.KBRootsRaw,
	}
}

func configDescribe(cfg Config) string {
	return "embed=" + cfg.EmbedModel
}
