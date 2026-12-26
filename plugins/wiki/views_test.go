package main

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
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

// TestShippedViews_ServedWithNoFiles proves an installed plugin serves its
// screens: its package installs the binary alone, so there is no pages folder in
// the working directory nor beside it.
func TestShippedViews_ServedWithNoFiles(t *testing.T) {
	want := map[string]string{}
	files, err := filepath.Glob(filepath.Join("pages", "*.glimmer.go"))
	if err != nil || len(files) < 3 {
		t.Fatalf("%d views in pages, %v", len(files), err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		kind, _ := plugin.ViewFileKind(filepath.Base(f))
		want[kind] = string(raw)
	}
	served := func() map[string]string {
		t.Helper()
		got := map[string]string{}
		for _, v := range loadViews() {
			if reasons := plugin.ValidateGoSource(v.Kind, []byte(v.Source)); len(reasons) > 0 {
				t.Errorf("%s: %s", v.Kind, strings.Join(reasons, "; "))
			}
			got[v.Kind] = v.Source
		}
		return got
	}

	t.Chdir(t.TempDir())
	if dir := viewsDir(); dir != "" {
		t.Fatalf("there is a views folder: %s", dir)
	}
	if got := served(); !maps.Equal(got, want) {
		t.Errorf("served %v", slices.Sorted(maps.Keys(got)))
	}
	// A folder with no view in it is nobody's edit of these.
	if err := os.Mkdir("pages", 0o755); err != nil {
		t.Fatal(err)
	}
	if got := served(); !maps.Equal(got, want) {
		t.Errorf("served %v beside an empty folder", slices.Sorted(maps.Keys(got)))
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

// TestShippedDraftsView_BindsTheDetailsFields proves the served drafts view
// binds every field of wiki.draft.details it shows, and that each bound
// target is a widget the view builds, so a renamed column or widget cannot
// leave a blank label unnoticed.
func TestShippedDraftsView_BindsTheDetailsFields(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("pages", "drafts.glimmer.go"))
	if err != nil {
		t.Fatal(err)
	}
	if reasons := plugin.ValidateGoSource("drafts.glimmer.go", raw); len(reasons) > 0 {
		t.Fatalf("drafts.glimmer.go: %s", strings.Join(reasons, "; "))
	}
	src := string(raw)
	for column, target := range map[string]string{
		"name": "wiki-drafts-name", "creator_name": "wiki-drafts-creator", "assignee_name": "wiki-drafts-assignee",
		"created": "wiki-drafts-created", "updated": "wiki-drafts-updated", "pages": "wiki-drafts-pages",
		"errors": "wiki-drafts-errors", "error": "wiki-drafts-check-error", "comments_text": "wiki-drafts-comments",
	} {
		if !strings.Contains(src, `{"Target": "`+target+`", "Column": "`+column+`"}`) {
			t.Errorf("the view does not bind %s to %s", column, target)
		}
		if !strings.Contains(src, `inputs.NewLabel("`+target+`"`) {
			t.Errorf("the view builds no label %s", target)
		}
	}
}

// TestShippedSignaturesView_ServedAndBound proves wiki.views.describe serves
// the shipped signatures view, and that every column it binds is a string
// wiki.signatures.state answers, shown in a widget the view builds.
func TestShippedSignaturesView_ServedAndBound(t *testing.T) {
	raw, err := viewsDescribe(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Views []struct {
			Kind   string `json:"kind"`
			Source string `json:"source"`
		} `json:"views"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	var src string
	for _, v := range out.Views {
		if v.Kind == "signatures" {
			src = v.Source
		}
	}
	if src == "" {
		t.Fatalf("describe serves no signatures view: %s", raw)
	}
	if reasons := plugin.ValidateGoSource("signatures.glimmer.go", []byte(src)); len(reasons) > 0 {
		t.Fatal(strings.Join(reasons, "; "))
	}

	answer, err := json.Marshal(signState{})
	if err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err := json.Unmarshal(answer, &row); err != nil {
		t.Fatal(err)
	}
	for column, widget := range map[string]string{
		"status_text":  `NewLabel("wiki-signatures-status"`,
		"signers_text": `NewLabel("wiki-signatures-signers"`,
		"signed_text":  `NewLabel("wiki-signatures-signed"`,
		"waiting_text": `NewLabel("wiki-signatures-waiting"`,
		"last_title":   `NewTextInput("wiki-signatures-title"`,
	} {
		if _, ok := row[column].(string); !ok {
			t.Errorf("wiki.signatures.state answers no string %s", column)
		}
		target := strings.Split(widget, `"`)[1]
		if !strings.Contains(src, `{"Target": "`+target+`", "Column": "`+column+`"}`) || !strings.Contains(src, "inputs."+widget) {
			t.Errorf("the view does not build and bind %s to %s", target, column)
		}
	}
}
