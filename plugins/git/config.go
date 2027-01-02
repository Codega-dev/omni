package main

import (
	"strings"
	"time"

	"example.com/omni/plugin"
)

// Defaults for the git file plugin. The pull interval documents the
// fast-forward granularity (~5m) and promises nothing about real-time
// freshness; subscribers learn about real changes via the git.changed
// event. These are the sane dev-install defaults: with no config file
// present the plugin still starts far enough to report needs-configuration
// for the repository URL.
const (
	defaultEndpoint     = "http://localhost:8080/query"
	defaultRepoDir      = "./.garnish-git"
	defaultPullInterval = 5 * time.Minute
	// Everybody else waits while a git command runs, but nobody for a clone: until it is
	// there nothing can be asked of the repository.
	defaultCommandTimeout = 2 * time.Minute
	defaultCloneTimeout   = 30 * time.Minute
)

// gitConfigProd is the RPM-installed file. gitOverlayPaths are the
// per-dev GUI-save targets (gitignored *.local.ini, one spelling per
// plausible CWD): saves in dev land here, never in the checked-in files
// below. gitDevPaths is the committed dev layer (blanks where the code
// default rules); gitBasePaths are the shipped read-only sources the
// schema derives from. Production first, then the repo fallbacks for dev;
// the third entries cover `go run .` from inside plugins/git.
const gitConfigProd = "/etc/omni/git-plugin.ini"

var gitOverlayPaths = []string{
	"configs/git-plugin.local.ini",
	"../../configs/git-plugin.local.ini",
}

var gitDevPaths = []string{
	"configs/git-plugin.dev.ini",
	"../../configs/git-plugin.dev.ini",
}

var gitBasePaths = []string{
	"configs/git-plugin.ini",
	"../../configs/git-plugin.ini",
}

// repoAnchor is the omni checkout the dev supervisor built this plugin
// from, parsed from --repo-dir in main (empty in production and in
// single-project dev).
var repoAnchor string

// gitBases resolves the shipped-base candidates lazily: repoAnchor is
// parsed in main, after init. Callers use this, never gitBasePaths directly.
func gitBases() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "git-plugin.ini"), gitBasePaths...)
}

// gitDevs anchors the committed dev layer the same way: without it a
// `dev --all` project server's plugin finds the shipped base but not
// the dev file that blanks the prod deploy-key path.
func gitDevs() []string {
	return append(plugin.RepoConfigBase(repoAnchor, "git-plugin.dev.ini"), gitDevPaths...)
}

// Config is the validated runtime configuration.
//
// Separation rule: every field comes from the config file (or a hardcoded
// default) — never from the environment. There are no secrets in the git
// plugin: GIT_SSH_KEY names the private-key file (config), while the key
// file itself stays on disk and never flows through config. GIT_SSH_COMMAND
// is derived at startup (ssh -i ...) and is not configured.
type Config struct {
	Endpoint     string
	RepoURL      string
	RepoDir      string
	SSHKey       string
	DraftPrefix  string
	PullInterval time.Duration
	// CommandTimeout and CloneTimeout stop a git command that takes longer: see
	// gitrepo.SetLimits.
	CommandTimeout time.Duration
	CloneTimeout   time.Duration
	// GroupID is GIT_GROUP_ID, the first repository's group, and Repositories
	// the others, GIT_REPOSITORIES, which RepositoriesList has as written.
	GroupID          string
	Repositories     []Repository
	RepositoriesList string
}

// loadGitConfig reads the config file and applies dev defaults. A non-empty
// return reason names the configuration fault the operator must fix; the
// caller reports it via RunUnconfigured instead of exiting — a missing value
// never fixes itself, so it belongs on the registration row, not in a crash
// loop.
func loadGitConfig() (Config, string) {
	files := plugin.ResolveIniFiles(gitConfigProd, gitOverlayPaths, gitDevs(), gitBases())
	return loadGitConfigFrom(plugin.ReadConfigMerged(files.Read...))
}

// loadGitConfigFrom is the pure core of loadGitConfig: values holds the ini
// pairs. Exported only for tests.
func loadGitConfigFrom(values map[string]string) (Config, string) {
	get := func(key string) string {
		return strings.TrimSpace(values[key])
	}

	endpoint := get("OMNI_ENDPOINT")
	if endpoint == "" {
		endpoint = defaultEndpoint
	}
	repoDir := get("GIT_REPO_DIR")
	if repoDir == "" {
		repoDir = defaultRepoDir
	}
	list := get("GIT_REPOSITORIES")
	cfg := Config{
		GroupID:          get("GIT_GROUP_ID"),
		RepositoriesList: list,

		Endpoint:     endpoint,
		RepoURL:      get("GIT_REPO_URL"),
		RepoDir:      repoDir,
		SSHKey:       get("GIT_SSH_KEY"),
		DraftPrefix:  get("GIT_DRAFT_PREFIX"),
		PullInterval: defaultPullInterval,

		CommandTimeout: defaultCommandTimeout,
		CloneTimeout:   defaultCloneTimeout,
	}
	// A fault names one value; the others still go back as they are. The
	// Plugins page shows them and a save writes them all to the file, so a
	// blank here would replace a good value with an empty one.
	fault := ""
	note := func(reason string) {
		if fault == "" {
			fault = reason
		}
	}
	for _, s := range []struct {
		key string
		d   *time.Duration
	}{{"GIT_PULL_INTERVAL", &cfg.PullInterval}, {"GIT_COMMAND_TIMEOUT", &cfg.CommandTimeout}, {"GIT_CLONE_TIMEOUT", &cfg.CloneTimeout}} {
		raw := get(s.key)
		if raw == "" {
			continue
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			note(s.key + " must be a positive Go duration (e.g. 5m)")
			continue
		}
		*s.d = d
	}
	if cfg.RepoURL == "" {
		note("GIT_REPO_URL is required")
	}
	repos, err := parseRepositories(list, cfg.SSHKey)
	if err != nil {
		note("GIT_REPOSITORIES: " + err.Error())
	}
	cfg.Repositories = repos
	return cfg, fault
}

// declareConfig announces the values this plugin owns so the plugins
// page renders them as a form. The schema derives from the shipped ini
// file (plugin.ParseIniSchema) — names, hints, types, and defaults live
// in configs/git-plugin.ini, so the form can never drift from the RPM.
// The plugin stays the authority: the schema and the redacted current
// values ride every registration frame, and the server only caches them.
// Values come from the loaded Config — never from os.Getenv — so the
// card shows what the plugin runs with.
// GIT_SSH_COMMAND is derived from GIT_SSH_KEY at startup and is not
// itself configurable.
//
// Note: GIT_SSH_KEY is a plain string field, not a secret — it names the
// private-key file (config, per above); the key material stays on disk
// and never flows through config. The old hand-written schema typed it
// secret, which redacted the path in the form and refused GUI edits with
// a secrets-manager pointer — friction with no safety gain, since paths
// are not credentials.
func declareConfig(p *plugin.Plugin, cfg Config) error {
	files := plugin.ResolveIniFiles(gitConfigProd, gitOverlayPaths, gitDevs(), gitBases())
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
	files := plugin.ResolveIniFiles(gitConfigProd, gitOverlayPaths, gitDevs(), gitBases())
	return plugin.ParseIniSchema(files.Schema, plugin.WithRestartDefault(true))
}

// declareValues maps the running Config onto the schema's value wire form.
// Every key must name a schema field (sets validate against it); every
// schema field needs an entry here or the form shows the schema default
// instead of what the plugin runs with.
func declareValues(cfg Config) map[string]any {
	return map[string]any{
		"OMNI_ENDPOINT":     cfg.Endpoint,
		"GIT_REPO_URL":      cfg.RepoURL,
		"GIT_REPO_DIR":      cfg.RepoDir,
		"GIT_SSH_KEY":       cfg.SSHKey,
		"GIT_DRAFT_PREFIX":  cfg.DraftPrefix,
		"GIT_PULL_INTERVAL": cfg.PullInterval.String(),
		"GIT_GROUP_ID":      cfg.GroupID,
		"GIT_REPOSITORIES":  cfg.RepositoriesList,

		"GIT_COMMAND_TIMEOUT": cfg.CommandTimeout.String(),
		"GIT_CLONE_TIMEOUT":   cfg.CloneTimeout.String(),
	}
}

// pullInterval reports the fast-forward pull cadence from the loaded Config.
func pullInterval(cfg Config) time.Duration {
	return cfg.PullInterval
}
