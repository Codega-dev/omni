package main

import (
	"maps"
	"strings"
	"testing"
	"time"

	"example.com/omni/plugin"
)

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
	// GIT_SSH_KEY names a file (config): it renders as an editable string,
	// never a redacted secret — the key material stays on disk either way.
	if key, ok := schema["GIT_SSH_KEY"]; !ok || key.Type != plugin.ConfigString {
		t.Errorf("GIT_SSH_KEY = %+v, want the string path field", key)
	}
	cfg, reason := loadGitConfigFrom(map[string]string{"GIT_REPO_URL": "git@example.com:org/repo.git"})
	if reason != "" {
		t.Fatalf("loadGitConfigFrom reported %q for a valid config", reason)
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

// TestAFaultKeepsTheOtherSettings: the Plugins page shows what the config
// holds and a save writes every value back, so a missing repository URL must
// not blank the rest. It did: the first save stored "0s" and the plugin
// refused its own file.
func TestAFaultKeepsTheOtherSettings(t *testing.T) {
	values := map[string]string{
		"GIT_REPO_DIR": "/var/cache/omni-git", "GIT_SSH_KEY": "/etc/omni/git-deploy-key",
		"GIT_DRAFT_PREFIX": "garnish-draft", "GIT_PULL_INTERVAL": "7m",
	}
	cfg, reason := loadGitConfigFrom(values)
	if reason != "GIT_REPO_URL is required" {
		t.Fatalf("reason = %q", reason)
	}
	if cfg.RepoDir != "/var/cache/omni-git" || cfg.SSHKey != "/etc/omni/git-deploy-key" ||
		cfg.DraftPrefix != "garnish-draft" || cfg.PullInterval != 7*time.Minute {
		t.Errorf("config with no URL = %+v, want the other settings kept", cfg)
	}
	values["GIT_REPO_URL"], values["GIT_PULL_INTERVAL"] = "https://example.com/r.git", "0s"
	cfg, reason = loadGitConfigFrom(values)
	if reason == "" {
		t.Fatal("0s was accepted")
	}
	if cfg.RepoURL != "https://example.com/r.git" || cfg.PullInterval != defaultPullInterval {
		t.Errorf("config with a bad interval = %+v, want the URL and the default interval", cfg)
	}
}

func TestLoadGitConfig_Durations(t *testing.T) {
	url := map[string]string{"GIT_REPO_URL": "git@example.com:org/repo.git"}
	cfg, reason := loadGitConfigFrom(url)
	if reason != "" || cfg.PullInterval != 5*time.Minute || cfg.CommandTimeout != 2*time.Minute || cfg.CloneTimeout != 30*time.Minute {
		t.Errorf("without settings: %+v, %q", cfg, reason)
	}
	for key, of := range map[string]func(Config) time.Duration{
		"GIT_PULL_INTERVAL":   func(c Config) time.Duration { return c.PullInterval },
		"GIT_COMMAND_TIMEOUT": func(c Config) time.Duration { return c.CommandTimeout },
		"GIT_CLONE_TIMEOUT":   func(c Config) time.Duration { return c.CloneTimeout },
	} {
		values := maps.Clone(url)
		values[key] = "90s"
		if cfg, reason := loadGitConfigFrom(values); reason != "" || of(cfg) != 90*time.Second {
			t.Errorf("%s = 90s: %+v, %q", key, cfg, reason)
		}
		for _, wrong := range []string{"0", "-1m", "soon"} {
			values[key] = wrong
			if _, reason := loadGitConfigFrom(values); !strings.Contains(reason, key) {
				t.Errorf("%s = %s: %q", key, wrong, reason)
			}
		}
	}
}
