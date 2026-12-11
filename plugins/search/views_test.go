package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"example.com/omni/plugin"
)

func writeSearchSource(t *testing.T, dir, kind, src string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, kind+".glimmer.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

func searchStatusSource() string {
	return `package views

//go:build ignore

func (s *Status) Build() {}
`
}

// loadSearchViews serves exactly the valid files: one view per kind,
// view empty (push-only card never fetches).
func TestLoadSearchViews_ServesValidFiles(t *testing.T) {
	dir := viewsTestDir(t)
	writeSearchSource(t, dir, "status", searchStatusSource())
	writeSearchSource(t, dir, "broken", "package views\n")

	views := loadSearchViews()
	if len(views) != 1 || views[0].Kind != "status" {
		t.Fatalf("views = %+v, want only status", views)
	}
	if views[0].View != "" {
		t.Errorf("view = %q, want push-only", views[0].View)
	}
}

// The describe envelope carries what garnish decodes: kind plus source,
// no view for push-only views.
func TestServeSearchViews_EnvelopeShape(t *testing.T) {
	dir := viewsTestDir(t)
	writeSearchSource(t, dir, "status", searchStatusSource())

	raw, err := serveSearchViews(context.Background(), nil)
	if err != nil {
		t.Fatalf("serveSearchViews: %v", err)
	}
	var out struct {
		Views []struct {
			Kind   string `json:"kind"`
			View   string `json:"view"`
			Source string `json:"source"`
		} `json:"views"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Views) != 1 || out.Views[0].Kind != "status" || out.Views[0].View != "" {
		t.Fatalf("envelope = %s", raw)
	}
	if out.Views[0].Source == "" {
		t.Error("envelope should carry the Go source")
	}
}

// The shipped .glimmer.go source must stay servable: a bad edit blanks
// the card instead of degrading. This parses every real
// cards/*.glimmer.go the way the loader's ValidateGoSource does (stdlib
// only, headless-safe).
func TestShippedViews_ValidateGoSource(t *testing.T) {
	entries, err := os.ReadDir("cards")
	if err != nil {
		t.Fatalf("read cards dir: %v", err)
	}
	checked := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".glimmer.go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("cards", e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		if reasons := plugin.ValidateGoSource(e.Name(), raw); len(reasons) > 0 {
			t.Errorf("%s: %s", e.Name(), strings.Join(reasons, "; "))
		}
		checked++
	}
	if checked == 0 {
		t.Error("no .glimmer.go views found to validate")
	}
}

// An invalid Go source is skipped, never served broken.
func TestLoadSearchViews_SkipsInvalidGoSource(t *testing.T) {
	dir := viewsTestDir(t)
	writeSearchSource(t, dir, "broken", "package views\n")

	if views := loadSearchViews(); len(views) != 0 {
		t.Errorf("views = %+v, want none served", views)
	}
}

// viewsTestDir returns an empty ./cards under a fresh working directory —
// the first place searchViewsDir looks — so a test serves exactly the files it
// writes there.
func viewsTestDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "cards")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	return dir
}
