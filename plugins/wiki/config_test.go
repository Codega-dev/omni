package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"example.com/omni-plugin-wiki/internal/brand"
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
	// The backend enum comes from the ini's options: directive.
	backend, ok := schema["WIKI_BACKEND"]
	if !ok || backend.Type != plugin.ConfigEnum || len(backend.Options) != 2 {
		t.Errorf("WIKI_BACKEND = %+v, want the server|git enum", backend)
	}
	cfg, reason := loadWikiConfigFrom(map[string]string{})
	if reason != "" {
		t.Fatalf("loadWikiConfigFrom reported %q for defaults", reason)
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

// TestLoadWikiConfig_BrokenBrandKeepsStarting pins the brand contract: a
// WIKI_BRAND_DIR whose brand.json is broken is logged and the plugin goes on
// with no brand; it never refuses to start.
func TestLoadWikiConfig_BrokenBrandKeepsStarting(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "brand.json"), []byte(`{"name":`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, reason := loadWikiConfigFrom(map[string]string{"WIKI_BRAND_DIR": dir})
	if reason != "" {
		t.Fatalf("loadWikiConfigFrom returned reason %q; a broken brand must not refuse to start", reason)
	}
	if cfg.BrandDir != dir {
		t.Errorf("BrandDir = %q, want %q", cfg.BrandDir, dir)
	}
	if !reflect.DeepEqual(cfg.Brand, brand.Brand{}) {
		t.Errorf("Brand = %+v, want the zero Brand on fault", cfg.Brand)
	}
}

// setRepoAnchor stands in for main's --repo-dir parse for one test.
func setRepoAnchor(t *testing.T, dir string) {
	t.Helper()
	old := repoAnchor
	repoAnchor = dir
	t.Cleanup(func() { repoAnchor = old })
}

// TestLoadWikiConfig_GuideChangeLog: the setting is off unless it says on, and a word
// that is neither is a fault.
func TestLoadWikiConfig_GuideChangeLog(t *testing.T) {
	for v, want := range map[string]bool{"": false, "off": false, "On": true, "true": true} {
		cfg, reason := loadWikiConfigFrom(map[string]string{"WIKI_GUIDE_CHANGE_LOG": v})
		if reason != "" || cfg.GuideChangeLog != want {
			t.Errorf("%q: %v, %q", v, cfg.GuideChangeLog, reason)
		}
	}
	if _, reason := loadWikiConfigFrom(map[string]string{"WIKI_GUIDE_CHANGE_LOG": "maybe"}); reason == "" {
		t.Error("a word that is neither was taken")
	}
}
