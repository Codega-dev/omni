package main

import (
	"encoding/json"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/validate"
)

func TestProblems(t *testing.T) {
	s := validateServer()
	ask := func(req map[string]any) (out vOut) {
		t.Helper()
		if err := json.Unmarshal(callHandler(t, s.problems, req), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	list := func(out vOut) string {
		var b strings.Builder
		for _, f := range out.Files {
			for _, fd := range f.Findings {
				b.WriteString(f.Path + " " + fd["code"].(string) + " " + fd["anchor"].(map[string]any)["target"].(string) + "\n")
			}
		}
		return b.String()
	}
	out := ask(nil)
	if got, want := list(out), "guides/start.md broken_link missing.md\n"; got != want {
		t.Errorf("published:\n%swant:\n%s", got, want)
	}
	if out.Head == "" || out.Counts.Errors != 1 || out.Counts.NewErrors != 0 {
		t.Errorf("head %q, counts %+v", out.Head, out.Counts)
	}
	// The draft has deleted a page that another one links to.
	if got, want := list(ask(map[string]any{"draft": "d1"})), "guides/start.md broken_link install.md#steps\nguides/start.md broken_link missing.md\n"; got != want {
		t.Errorf("draft:\n%swant:\n%s", got, want)
	}
	if _, err := s.problems(t.Context(), []byte(`{"severity":"loud"}`)); err == nil {
		t.Error("an unknown severity is taken")
	}
}

func TestProblems_ErrorsOnly(t *testing.T) {
	src := treeSource{map[string]map[string]string{"": {
		"a.md": pg("[x]()\n"),
		"b.md": pg("[x]() [y](gone.md)\n"),
	}}}
	s := validateServer()
	s.val = validate.NewEngine(src)
	for _, c := range []struct {
		severity     string
		files, first int
	}{{"error", 1, 1}, {"", 2, 1}, {"error", 1, 1}} {
		var out vOut
		if err := json.Unmarshal(callHandler(t, s.problems, map[string]any{"severity": c.severity}), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Files) != c.files || len(out.Files[0].Findings) != c.first || out.Counts.Errors != 1 || out.Counts.Warnings != 2 {
			t.Errorf("severity %q: %+v", c.severity, out)
		}
	}
}
