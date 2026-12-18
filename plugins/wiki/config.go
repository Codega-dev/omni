package main

import (
	"fmt"
	"path"
	"strings"

	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni/plugin"
)

// Defaults for the wiki plugin. The git backend is the production default:
// it reads through the git plugin's worktrees and reloads on the
// git.changed event. The search repo id defaults to "-" (indexing disabled)
// because an empty value is indistinguishable from unset.
const (
	defaultEndpoint     = "http://localhost:8080/query"
	defaultBackend      = "git"
	defaultSearchRepoID = "-"
)

// wikiConfigProd is the RPM-installed file. wikiOverlayPaths are the
// per-dev GUI-save targets (gitignored *.local.ini, one spelling per
// plausible CWD): saves in dev land here, never in the checked-in file
// below. wikiBasePaths are the shipped read-only sources the schema
// derives from — already dev-clean (localhost endpoint, code-matching
// defaults), so wiki needs no committed dev file. Production first, then
// the repo fallback for dev; the third entry covers `go run .` from
// inside plugins/wiki.
const wikiConfigProd = "/etc/omni/wiki-plugin.ini"

var wikiOverlayPaths = []string{
	"configs/wiki-plugin.local.ini",
	"../../configs/wiki-plugin.local.ini",
}

var wikiBasePaths = []string{
	"configs/wiki-plugin.ini",
	"../../configs/wiki-plugin.ini",
}

// repoAnchor is the omni checkout the dev supervisor built this plugin
// from, parsed from --repo-dir in main (empty in production and in
// single-project dev).
var repoAnchor string

// wikiBases resolves the shipped-base candidates lazily: repoAnchor is
// parsed in main, after init. Callers use this, never wikiBasePaths directly.
func wikiBases() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "wiki-plugin.ini"), wikiBasePaths...)
}

// Config is the validated runtime configuration.
//
// Separation rule: every field comes from the config file (or a hardcoded
// default) — never from the environment. There are no secrets in the wiki
// plugin.
type Config struct {
	Endpoint     string
	Backend      string
	GitWorktree  string
	SearchRepoID string
	// LanguageFolders is WIKI_LANGUAGE_FOLDERS as written, and SignScope what it
	// means for signatures. The zero SignScope covers every page.
	LanguageFolders string
	SignScope       sign.Scope
}

// loadWikiConfig reads the config file and applies dev defaults. A non-empty
// return reason names the configuration fault the operator must fix; the
// caller reports it via RunUnconfigured instead of exiting — a missing value
// never fixes itself, so it belongs on the registration row, not in a crash
// loop.
func loadWikiConfig() (Config, string) {
	files := plugin.ResolveIniFiles(wikiConfigProd, wikiOverlayPaths, nil, wikiBases())
	return loadWikiConfigFrom(plugin.ReadConfigMerged(files.Read...))
}

// loadWikiConfigFrom is the pure core of loadWikiConfig: values holds the ini
// pairs. Exported only for tests.
func loadWikiConfigFrom(values map[string]string) (Config, string) {
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}

	endpoint := get("OMNI_ENDPOINT")
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	backend := strings.ToLower(get("WIKI_BACKEND"))
	if backend == "" {
		backend = defaultBackend
	}
	if backend != "server" && backend != "git" {
		return Config{Endpoint: endpoint}, fmt.Sprintf("unknown WIKI_BACKEND %q (expected server or git)", backend)
	}
	searchRepoID := get("WIKI_SEARCH_REPO_ID")
	if searchRepoID == "" {
		searchRepoID = defaultSearchRepoID
	}
	folders := get("WIKI_LANGUAGE_FOLDERS")
	scope, err := parseLanguageFolders(folders)
	if err != nil {
		return Config{Endpoint: endpoint}, fmt.Sprintf("WIKI_LANGUAGE_FOLDERS: %v", err)
	}
	return Config{
		Endpoint:        endpoint,
		Backend:         backend,
		GitWorktree:     get("WIKI_GIT_WORKTREE"),
		SearchRepoID:    searchRepoID,
		LanguageFolders: folders,
		SignScope:       scope,
	}, ""
}

// parseLanguageFolders reads the comma-separated language folders of the
// repository, the default language first ("content/en, content/de"). Only pages
// in the default language are signed: the others are translations of them.
//
// **Ensures:** an empty list covers every page.
// **On folders that are not clean relative paths or do not share one parent:**
// an error.
func parseLanguageFolders(list string) (sign.Scope, error) {
	var sc sign.Scope
	for _, f := range strings.Split(list, ",") {
		if f = strings.Trim(strings.TrimSpace(f), "/"); f == "" {
			continue
		}
		if err := checkRelPath(f); err != nil {
			return sign.Scope{}, fmt.Errorf("%q is not a folder of the repository", f)
		}
		if len(sc.Languages) == 0 {
			sc.ContentDir, sc.DefaultLanguage = path.Dir(f), path.Base(f)
		} else if path.Dir(f) != sc.ContentDir {
			return sign.Scope{}, fmt.Errorf("%q is not beside the first language folder", f)
		}
		sc.Languages = append(sc.Languages, path.Base(f))
	}
	return sc, nil
}

// declareConfig announces the values this plugin owns so the plugins
// page renders them as a form. The schema derives from the shipped ini
// file (plugin.ParseIniSchema) — names, hints, types, and defaults live
// in configs/wiki-plugin.ini, so the form can never drift from the RPM.
// The plugin stays the authority: the schema and the redacted current
// values ride every registration frame, and the server only caches them.
// Values come from the loaded Config — never from os.Getenv — so the
// card shows what the plugin runs with. A schema-derive failure (missing
// ini) is returned for main to route into the unconfigured path — never
// fatal here, so a wrong working directory registers dark instead of
// crash-looping.
func declareConfig(p *plugin.Plugin, cfg Config) error {
	files := plugin.ResolveIniFiles(wikiConfigProd, wikiOverlayPaths, nil, wikiBases())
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

// configSchema derives the schema from the shipped ini file. Split from
// declareConfig so tests pin the schema and the values map against each
// other: a Config field without an ini entry (or vice versa) fails
// TestDeclareValues_MatchIniSchema instead of silently ignoring saves.
func configSchema() ([]plugin.ConfigField, error) {
	files := plugin.ResolveIniFiles(wikiConfigProd, wikiOverlayPaths, nil, wikiBases())
	return plugin.ParseIniSchema(files.Schema, plugin.WithRestartDefault(true))
}

// declareValues maps the running Config onto the schema's value wire form.
// Every key must name a schema field (sets validate against it); every
// schema field needs an entry here or the form shows the schema default
// instead of what the plugin runs with.
func declareValues(cfg Config) map[string]any {
	return map[string]any{
		"OMNI_ENDPOINT":       cfg.Endpoint,
		"WIKI_BACKEND":        cfg.Backend,
		"WIKI_GIT_WORKTREE":   cfg.GitWorktree,
		"WIKI_SEARCH_REPO_ID": cfg.SearchRepoID,

		"WIKI_LANGUAGE_FOLDERS": cfg.LanguageFolders,
	}
}
