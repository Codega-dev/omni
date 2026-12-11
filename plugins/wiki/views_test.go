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

func writeViewSource(t *testing.T, dir, kind, src string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, kind+".glimmer.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
}

func statusViewSource() string {
	return `package views

//go:build ignore

func (d *Drafts) Build() {}
`
}

// loadViews serves exactly the valid files: one view per kind, view
// empty (push-only dialogs never fetch), invalid files skipped.
func TestLoadViews_ServesValidFiles(t *testing.T) {
	dir := viewsTestDir(t)
	writeViewSource(t, dir, "drafts", statusViewSource())
	writeViewSource(t, dir, "broken", "package views\n")

	views := loadViews()
	if len(views) != 1 || views[0].Kind != "drafts" {
		t.Fatalf("views = %+v, want only drafts", views)
	}
	if views[0].View != "" {
		t.Errorf("view = %q, want push-only", views[0].View)
	}
}

// The describe envelope carries what garnish decodes: kind plus source,
// no view for push-only views.
func TestViewsDescribe_EnvelopeShape(t *testing.T) {
	dir := viewsTestDir(t)
	writeViewSource(t, dir, "drafts", statusViewSource())

	raw, err := viewsDescribe(context.Background(), nil)
	if err != nil {
		t.Fatalf("viewsDescribe: %v", err)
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
	if len(out.Views) != 1 || out.Views[0].Kind != "drafts" || out.Views[0].View != "" {
		t.Fatalf("envelope = %s", raw)
	}
	if out.Views[0].Source == "" {
		t.Error("envelope should carry the Go source")
	}
}

// The shipped .glimmer.go sources must stay servable: a bad edit blanks
// the view instead of degrading. This parses every real
// pages/*.glimmer.go the way the loader's ValidateGoSource does (stdlib
// only, headless-safe).
func TestShippedViews_ValidateGoSource(t *testing.T) {
	entries, err := os.ReadDir("pages")
	if err != nil {
		t.Fatalf("read pages dir: %v", err)
	}
	checked := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".glimmer.go") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("pages", e.Name()))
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

// viewsTestDir returns an empty ./cards under a fresh working directory —
// the first place viewsDir looks — so a test serves exactly the files it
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
