package plugin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The envelope is the wire contract with garnish: {"views": [{kind,
// view, source}]}. A rename on either side breaks every remote plugin
// view silently, so this pins the exact bytes.
func TestServeViewsDescribe_EnvelopeShape(t *testing.T) {
	src := "package views\n\nfunc (s *Status) Build() {}\n"
	fn := ServeViewsDescribe([]View{{
		Kind:   "status",
		View:   "status",
		Source: src,
	}})
	raw, err := fn(context.Background(), nil)
	if err != nil {
		t.Fatalf("ServeViewsDescribe: %v", err)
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
	if len(out.Views) != 1 || out.Views[0].Kind != "status" || out.Views[0].View != "status" {
		t.Fatalf("envelope = %s", raw)
	}
	if out.Views[0].Source != src {
		t.Errorf("source = %q, want the Go bytes", out.Views[0].Source)
	}
}

// The states key is additive: entries without variants omit it
// (byte-identical to the pinned shape above), entries with variants
// carry state/source pairs the survey parses into StateDocs.
func TestServeViewsDescribe_StatesEnvelope(t *testing.T) {
	fn := ServeViewsDescribe([]View{{
		Kind:   "helpdesk",
		Source: "package views\n\nfunc (h *Helpdesk) Build() {}\n",
		States: []StateView{
			{State: "Open", Source: "package views\n\nfunc (h *Open) Build() {}\n"},
			{State: "Resolved", Source: "package views\n\nfunc (h *Resolved) Build() {}\n"},
		},
	}})
	raw, err := fn(context.Background(), nil)
	if err != nil {
		t.Fatalf("ServeViewsDescribe: %v", err)
	}
	var out struct {
		Views []struct {
			Kind   string `json:"kind"`
			States []struct {
				State  string `json:"state"`
				Source string `json:"source"`
			} `json:"states"`
		} `json:"views"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Views) != 1 || len(out.Views[0].States) != 2 {
		t.Fatalf("envelope = %s", raw)
	}
	if out.Views[0].States[0].State != "Open" || !strings.Contains(out.Views[0].States[1].Source, "Resolved") {
		t.Errorf("states = %+v", out.Views[0].States)
	}
}

func TestValidateGoSource(t *testing.T) {
	good := []byte("package views\n\nfunc (s *Status) Build() {\n}\n")
	if reasons := ValidateGoSource("status.glimmer.go", good); len(reasons) != 0 {
		t.Errorf("valid source rejected: %v", reasons)
	}
	bad := []byte("package views\n\nfunc NoReceiver() {}\n")
	if reasons := ValidateGoSource("bad.glimmer.go", bad); len(reasons) == 0 {
		t.Error("source without Build accepted")
	}
	unparseable := []byte("package views\nfunc ( {")
	if reasons := ValidateGoSource("broken.glimmer.go", unparseable); len(reasons) == 0 {
		t.Error("unparseable source accepted")
	}
}

// LoadViewsFromDir reads cards/, pages/, and the root, with pages/
// winning on duplicate kinds.
func TestLoadViewsFromDir_Subdirs(t *testing.T) {
	dir := t.TempDir()
	legacy := "package views\n\n//go:build ignore\n\nfunc (b *Bugs) Build() {}\n"
	override := "package views\n\n//go:build ignore\n\nfunc (b *Bugs) Build() {} // pages\n"
	write := func(sub, name, src string) {
		t.Helper()
		if sub != "" {
			if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, sub, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("", "bugs.glimmer.go", legacy)
	write("cards", "row.glimmer.go", legacy)
	write("pages", "bugs.glimmer.go", override)
	write("", "notes.txt", "ignored")
	views, rejected := LoadViewsFromDir(dir)
	if len(rejected) != 0 {
		t.Fatalf("rejected = %v", rejected)
	}
	if len(views) != 2 {
		t.Fatalf("views = %+v, want bugs + row", views)
	}
	for _, v := range views {
		if v.Kind == "bugs" && v.Source != override {
			t.Errorf("bugs source = %q, want the pages/ override", v.Source)
		}
	}
}

func TestViewFileKind(t *testing.T) {
	if k, ok := ViewFileKind("status.glimmer.go"); !ok || k != "status" {
		t.Errorf("glimmer.go kind = %q %v", k, ok)
	}
	if _, ok := ViewFileKind("status.glimmer"); ok {
		t.Error("legacy glimmer accepted as view")
	}
	if _, ok := ViewFileKind("notes.md"); ok {
		t.Error("notes.md accepted as view")
	}
}
