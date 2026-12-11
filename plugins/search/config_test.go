package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	// The capitalised prose opener must stay doc, never an enum directive.
	if src, ok := schema["SEARCH_SOURCES"]; !ok || src.Type != plugin.ConfigString {
		t.Errorf("SEARCH_SOURCES = %+v, want the string field (prose is not a directive)", src)
	}
	cfg := loadSearchConfigFrom(map[string]string{}, "", "")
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

// TestLoadSearchConfig_DevLayerViaRepoDir: under `dev --all` a project
// server's search plugin runs in the project directory. The committed dev
// layer must resolve through --repo-dir like the shipped base does, or
// the base's prod peer-auth URL wins and the plugin cannot connect.
func TestLoadSearchConfig_DevLayerViaRepoDir(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	setRepoAnchor(t, root)
	cfg, _ := loadSearchConfig()
	if got := cfg.DatabaseURL; got != defaultDatabaseURL {
		t.Errorf("DatabaseURL = %q, want the dev default %q (dev layer blanks the prod URL)", got, defaultDatabaseURL)
	}
}

// TestLoadSearchConfig_OverlayViaRepoDir: the per-dev overlay (GUI saves,
// local edits) must resolve through --repo-dir like the dev and base
// layers do, or it silently stops applying outside the checkout project
// and the plugin runs the shipped/embed defaults instead.
func TestLoadSearchConfig_OverlayViaRepoDir(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "configs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "configs", "search-plugin.local.ini"),
		[]byte("SEARCH_SYNC_WORKERS = 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	setRepoAnchor(t, root)
	cfg, _ := loadSearchConfig()
	if got := cfg.SyncWorkers; got != 42 {
		t.Errorf("SyncWorkers = %d, want 42 (overlay via --repo-dir)", got)
	}
}

// setRepoAnchor stands in for main's --repo-dir parse for one test.
func setRepoAnchor(t *testing.T, dir string) {
	t.Helper()
	old := repoAnchor
	repoAnchor = dir
	t.Cleanup(func() { repoAnchor = old })
}

// TestLoadSearchConfigAt_SecretsFileNotEnvironment pins that LLM_API_KEY
// comes from the plugin's secrets file: set only in the environment it
// changes nothing, and the file value is used.
func TestLoadSearchConfigAt_SecretsFileNotEnvironment(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "absent.secrets")
	t.Setenv("LLM_API_KEY", "from-env")

	cfg, _ := loadSearchConfigAt(nil, []string{missing}, "")
	if cfg.LLMAPIKey != "" {
		t.Errorf("LLMAPIKey = %q with no secrets file; the environment must be ignored", cfg.LLMAPIKey)
	}

	secrets := filepath.Join(dir, "search-plugin.secrets")
	if err := os.WriteFile(secrets, []byte("LLM_API_KEY = file-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, gotSecrets := loadSearchConfigAt(nil, []string{missing, secrets}, "")
	if cfg.LLMAPIKey != "file-key" {
		t.Errorf("LLMAPIKey = %q, want the secrets-file value", cfg.LLMAPIKey)
	}
	if gotSecrets["LLM_API_KEY"] != "file-key" {
		t.Error("the secrets map is not returned for the enrol token")
	}
}

// dbName returns the database path component of a Postgres URL.
func dbName(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return strings.TrimPrefix(u.Path, "/")
}

// TestLoadSearchConfigFrom_DatabasePerProject pins the dev --all rule: the
// DEFAULT database is per project so two servers' search plugins never
// share tables, while an explicitly configured URL is never rewritten.
func TestLoadSearchConfigFrom_DatabasePerProject(t *testing.T) {
	cfg := loadSearchConfigFrom(map[string]string{}, "", "codega")
	if got := dbName(t, cfg.DatabaseURL); got != "omni_codega_search" {
		t.Errorf("project codega: database = %q, want omni_codega_search", got)
	}
	explicit := "postgres://u@db.example/custom"
	cfg = loadSearchConfigFrom(map[string]string{"SEARCH_DATABASE_URL": explicit}, "", "codega")
	if cfg.DatabaseURL != explicit {
		t.Errorf("explicit URL = %q, want it untouched (%q)", cfg.DatabaseURL, explicit)
	}
	cfg = loadSearchConfigFrom(map[string]string{}, "", "")
	if got := dbName(t, cfg.DatabaseURL); got != "omni_search" {
		t.Errorf("no project: database = %q, want omni_search", got)
	}
}

// A gitignored overlay written before VECSTORE_DIR was removed still carries
// the key. It must be ignored, not stop the plugin from loading its config.
func TestLoadSearchConfigAt_LeftoverVecstoreKeyIgnored(t *testing.T) {
	ini := filepath.Join(t.TempDir(), "search-plugin.ini")
	if err := os.WriteFile(ini, []byte("VECSTORE_DIR = /old/vecstore\nOMNI_ENDPOINT = http://example.test/query\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _ := loadSearchConfigAt([]string{ini}, nil, "")
	if cfg.Endpoint != "http://example.test/query" {
		t.Fatalf("Endpoint = %q, the other keys must still load", cfg.Endpoint)
	}
	for k := range declareValues(cfg) {
		if k == "VECSTORE_DIR" {
			t.Fatal("VECSTORE_DIR is still declared")
		}
	}
}
