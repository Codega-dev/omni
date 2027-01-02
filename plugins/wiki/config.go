package main

import (
	"errors"
	"fmt"
	"log"
	"net/url"
	"path"
	"strings"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/brand"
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
// default), or from the brand folder that file names — never from the
// environment. There are no secrets in the wiki plugin.
type Config struct {
	Endpoint     string
	Backend      string
	GitWorktree  string
	SearchRepoID string
	// Content is what pages may hold: see contentConfig.
	Content contentConfig
	// ContentDir is WIKI_CONTENT_DIR without slashes at its ends: the folder of
	// the repository that is the wiki's root, "" for the repository's own.
	ContentDir string
	// LanguageFolders is WIKI_LANGUAGE_FOLDERS as written, and SignScope what it
	// means for signatures, with paths from the wiki's root. The zero SignScope
	// covers every page.
	LanguageFolders string
	SignScope       sign.Scope
	// GuideChangeLog is WIKI_GUIDE_CHANGE_LOG: see changeLogGate.
	GuideChangeLog bool
	// BrandDir is WIKI_BRAND_DIR as written: the folder holding brand.json and
	// its pictures, or empty for no brand.
	BrandDir string
	// ImprovePrompt is WIKI_IMPROVE_PROMPT as written: "" for improvePrompt, noImprove
	// for no wiki.improve.
	ImprovePrompt string
	// Brand is the brand loaded from BrandDir. It is the zero Brand when
	// BrandDir is unset or its folder could not be read.
	Brand brand.Brand
	// Name is the repository's name in WIKI_REPOSITORIES, "" for the first one.
	// Title and Description are for people. GroupID is the group whose wiki roles
	// reach the repository, "" for everybody's (one repository only).
	Name, Title, Description, GroupID string
	// GitRepo is the repository's name in the git plugin, "" for its first.
	GitRepo string
	// RulesPage is WIKI_RULES_PAGE: the path of the page whose rules wiki.check_text
	// holds a text against, "" for none.
	RulesPage string
	// Repositories are the others, and RepositoriesList what WIKI_REPOSITORIES says.
	Repositories     []Config
	RepositoriesList string
	// Notify is whether people are mailed about drafts (notify.go); MailName
	// is what such mail calls the wiki and AppURL its web address, for links.
	Notify           bool
	MailName, AppURL string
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
	content, err := parseContentConfig(get)
	if err != nil {
		return Config{Endpoint: endpoint}, err.Error()
	}
	contentDir, err := parseContentDir(get("WIKI_CONTENT_DIR"))
	if err == nil && contentDir != "" && backend != "git" {
		err = errors.New("needs WIKI_BACKEND = git")
	}
	if err != nil {
		return Config{Endpoint: endpoint}, fmt.Sprintf("WIKI_CONTENT_DIR: %v", err)
	}
	notify, mailName, appURL, err := parseNotices(get("WIKI_NOTIFY"), get("WIKI_MAIL_NAME"), get("WIKI_APP_URL"))
	if err != nil {
		return Config{Endpoint: endpoint}, err.Error()
	}
	folders := get("WIKI_LANGUAGE_FOLDERS")
	scope, err := parseLanguageFolders(folders, contentDir)
	if err != nil {
		return Config{Endpoint: endpoint}, fmt.Sprintf("WIKI_LANGUAGE_FOLDERS: %v", err)
	}
	changeLog := false
	switch v := strings.ToLower(get("WIKI_GUIDE_CHANGE_LOG")); v {
	case "on", "true":
		changeLog = true
	case "", "off", "false":
	default:
		return Config{Endpoint: endpoint}, fmt.Sprintf("WIKI_GUIDE_CHANGE_LOG: %q is not on or off", v)
	}
	brandDir := get("WIKI_BRAND_DIR")
	var loadedBrand brand.Brand
	if brandDir != "" {
		b, err := brand.Load(brandDir)
		if err != nil {
			// A brand folder is optional decoration: a fault is logged once
			// and the plugin goes on with no brand, never registering as
			// unconfigured.
			log.Printf("wiki plugin: WIKI_BRAND_DIR: %v — continuing with no brand", err)
		} else {
			loadedBrand = b
		}
	}
	rulesPage := strings.TrimPrefix(get("WIKI_RULES_PAGE"), "/")
	if rulesPage != "" && !strings.HasSuffix(rulesPage, ".md") {
		return Config{Endpoint: endpoint}, fmt.Sprintf("WIKI_RULES_PAGE: %q is not a page's file path, such as writing/rules.md", rulesPage)
	}
	cfg := Config{
		Title:            get("WIKI_TITLE"),
		Description:      get("WIKI_DESCRIPTION"),
		GroupID:          get("WIKI_GROUP_ID"),
		GitRepo:          get("WIKI_GIT_REPO"),
		RepositoriesList: get("WIKI_REPOSITORIES"),

		Endpoint:        endpoint,
		Backend:         backend,
		GitWorktree:     get("WIKI_GIT_WORKTREE"),
		SearchRepoID:    searchRepoID,
		Content:         content,
		ContentDir:      contentDir,
		LanguageFolders: folders,
		SignScope:       scope,
		GuideChangeLog:  changeLog,
		BrandDir:        brandDir,
		RulesPage:       rulesPage,
		ImprovePrompt:   get("WIKI_IMPROVE_PROMPT"),
		Brand:           loadedBrand,
		Notify:          notify,
		MailName:        mailName,
		AppURL:          appURL,
	}
	repos, reason := loadRepositories(values, cfg)
	if reason != "" {
		return Config{Endpoint: endpoint}, reason
	}
	cfg.Repositories = repos
	return cfg, ""
}

// parseNotices reads the settings of mail about drafts: off unless WIKI_NOTIFY
// is "on".
//
// **On any other value, or an address that is not an http(s) one:** an error.
func parseNotices(notify, name, appURL string) (bool, string, string, error) {
	switch strings.ToLower(notify) {
	case "", "on", "off":
	default:
		return false, "", "", fmt.Errorf("unknown WIKI_NOTIFY %q (expected on or off)", notify)
	}
	if appURL != "" {
		if u, err := url.Parse(appURL); err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
			return false, "", "", fmt.Errorf("WIKI_APP_URL: %q is not a web address", appURL)
		}
	}
	return strings.EqualFold(notify, "on"), name, appURL, nil
}

// parseContentDir reads the folder of the repository that is the wiki's root.
//
// **Ensures:** "", "." and "/" are the repository's root, which answers "".
// **On a folder that is not a clean relative path, or that is one of the folders
// the wiki knows beside its pages (static, pdf, _drafts) or in one:** an error.
func parseContentDir(dir string) (string, error) {
	dir = strings.TrimPrefix(strings.Trim(strings.TrimSpace(dir), "/"), "./")
	if dir == "" || dir == "." {
		return "", nil
	}
	if err := checkRelPath(dir); err != nil {
		return "", fmt.Errorf("%q is not a folder of the repository", dir)
	}
	if backend.IsRepoFolder(dir) {
		return "", fmt.Errorf("%q does not hold pages: static, pdf and _drafts have uses of their own", dir)
	}
	return dir, nil
}

// parseLanguageFolders reads the comma-separated language folders, the default
// language first ("content/en, content/de"). They are written from the
// repository's root, as WIKI_CONTENT_DIR is; the scope has them from the wiki's.
// Only pages in the default language are signed: the others are translations of
// them.
//
// **Ensures:** an empty list covers every page.
// **On folders that are not clean relative paths or do not share one parent, or,
// with a content folder, are not directly in it:** an error.
func parseLanguageFolders(list, contentDir string) (sign.Scope, error) {
	var sc sign.Scope
	for _, f := range strings.Split(list, ",") {
		if f = strings.Trim(strings.TrimSpace(f), "/"); f == "" {
			continue
		}
		if err := checkRelPath(f); err != nil {
			return sign.Scope{}, fmt.Errorf("%q is not a folder of the repository", f)
		}
		if contentDir != "" {
			if path.Dir(f) != contentDir {
				return sign.Scope{}, fmt.Errorf("%q is not directly in the content folder: write it as %s/%s", f, contentDir, path.Base(f))
			}
			f = path.Base(f)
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
	fields, err := plugin.ParseIniSchema(files.Schema, plugin.WithRestartDefault(true))
	if err != nil {
		return nil, err
	}
	// WIKI_BRAND_DIR is optional and empty by default; declare it here when
	// the shipped ini does not carry it yet.
	for _, f := range fields {
		if f.Name == "WIKI_BRAND_DIR" {
			return fields, nil
		}
	}
	return append(fields, plugin.ConfigField{
		Name:            "WIKI_BRAND_DIR",
		Label:           "Brand folder",
		Type:            plugin.ConfigString,
		Doc:             "Folder holding brand.json and up to two PNG pictures for printed documents. Leave empty for no brand.",
		RestartRequired: true,
	}), nil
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
		"WIKI_IMAGE_HOSTS":    cfg.Content.imageHosts,
		"WIKI_INLINE_IMAGES":  cfg.Content.inlineImages,
		"WIKI_ICONS_FILE":     cfg.Content.iconsFile,

		"WIKI_CONTENT_DIR":      cfg.ContentDir,
		"WIKI_LANGUAGE_FOLDERS": cfg.LanguageFolders,
		"WIKI_GUIDE_CHANGE_LOG": map[bool]string{true: "on", false: "off"}[cfg.GuideChangeLog],
		"WIKI_BRAND_DIR":        cfg.BrandDir,
		"WIKI_RULES_PAGE":       cfg.RulesPage,
		"WIKI_IMPROVE_PROMPT":   cfg.ImprovePrompt,

		"WIKI_TITLE":        cfg.Title,
		"WIKI_DESCRIPTION":  cfg.Description,
		"WIKI_GROUP_ID":     cfg.GroupID,
		"WIKI_GIT_REPO":     cfg.GitRepo,
		"WIKI_REPOSITORIES": cfg.RepositoriesList,
		"WIKI_NOTIFY":       map[bool]string{true: "on", false: "off"}[cfg.Notify],
		"WIKI_MAIL_NAME":    cfg.MailName,
		"WIKI_APP_URL":      cfg.AppURL,
	}
}
