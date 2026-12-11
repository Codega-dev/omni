package main

import (
	"path/filepath"
	"testing"
)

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

// TestLoadEarsConfig_DevLayerViaRepoDir: under `dev --all` a project
// server's ears plugin runs in the project directory. The committed dev
// layer must resolve through --repo-dir like the shipped base does, or
// the base's prod model path wins and the plugin tries to load models
// that were never installed there.
func TestLoadEarsConfig_DevLayerViaRepoDir(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	setRepoAnchor(t, root)
	cfg := loadEarsConfig()
	if cfg.ModelDir != "" {
		t.Errorf("ModelDir = %q, want empty (dev layer blanks the prod model path)", cfg.ModelDir)
	}
}

// setRepoAnchor stands in for main's --repo-dir parse for one test.
func setRepoAnchor(t *testing.T, dir string) {
	t.Helper()
	old := repoAnchor
	repoAnchor = dir
	t.Cleanup(func() { repoAnchor = old })
}
