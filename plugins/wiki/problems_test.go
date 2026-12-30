package main

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"example.com/omni/plugin"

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

func TestProblemRows(t *testing.T) {
	s := validateServer()
	s.val = validate.NewEngine(treeSource{map[string]map[string]string{"": {
		"a.md":          pg("[x]()\n"),
		"b.md":          pg("[x]() [y](gone.md)\n"),
		"c d/_index.md": pg("[z](gone.md)\n"),
	}, "fixed": {"a.md": pg("Nothing.\n")}}})
	ask := func(req map[string]any) (out struct {
		Note     string
		Listed   bool
		Warnings bool
		plugin.Rows
	}) {
		t.Helper()
		req["rows"] = true
		if err := json.Unmarshal(callHandler(t, s.problems, req), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	list := func(rows []plugin.Row) (out []string) {
		for _, r := range rows {
			out = append(out, fmt.Sprintf("%s|%s|%v|%v", r.Label, r.Icon, r.Open, r.Record["href"]))
			for _, k := range r.Kids {
				out = append(out, fmt.Sprintf("  %s|%s|%s|%v", k.Label, k.Detail, k.Icon, k.Record["href"]))
			}
		}
		return out
	}
	title := s.titleOf
	snap, err := s.val.Snapshot(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	b, index := title(t.Context(), snap, "b.md"), title(t.Context(), snap, "c d/_index.md")
	detail := func(path string, at int) string {
		for _, f := range snap.Everything().Files {
			if f.Path == path {
				return f.Findings[at].Message
			}
		}
		return ""
	}
	got := ask(map[string]any{})
	errorAt := 0
	for i, f := range snap.Everything().Files[1].Findings {
		if f.Severity == validate.SeverityError {
			errorAt = i
		}
	}
	if want := []string{
		b + "  ·  /b.md|description|true|/b.md", "  Line 4|" + detail("b.md", errorAt) + "|error|/b.md",
		index + "  ·  /c d/_index.md|description|true|/c%20d/_index.md", "  Line 4|" + detail("c d/_index.md", 0) + "|error|/c%20d/_index.md",
	}; !slices.Equal(list(got.Rows.Rows), want) {
		t.Errorf("errors:\n%q\nwant\n%q", list(got.Rows.Rows), want)
	}
	if got.Note != "The published pages have 2 errors and 2 warnings." || !got.Listed || !got.Warnings || got.Total != 2 {
		t.Errorf("answer %+v", got)
	}
	if got := ask(map[string]any{"warnings": true}); got.Total != 3 || len(got.Rows.Rows[1].Kids) != 2 {
		t.Errorf("with the warnings: %+v", got.Rows)
	}
	if got := ask(map[string]any{"offset": 1, "limit": 1}); got.Total != 2 || len(got.Rows.Rows) != 1 || got.Rows.Rows[0].Key != "c d/_index.md" {
		t.Errorf("the second window: %+v", got.Rows)
	}
	if got := ask(map[string]any{"draft": "fixed"}); got.Note != "This draft has no problems." || got.Listed || got.Warnings || got.Total != 0 {
		t.Errorf("without a problem: %+v", got)
	}
}

// The columns that the page shows are fields of the answer.
func TestProblemsPage_ShowsTheAnswer(t *testing.T) {
	src, err := os.ReadFile("pages/problems.glimmer.go")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(problemList{})
	if err != nil {
		t.Fatal(err)
	}
	var answer map[string]any
	if err := json.Unmarshal(raw, &answer); err != nil {
		t.Fatal(err)
	}
	_, records, _ := strings.Cut(string(src), `"Records"`)
	records, _, _ = strings.Cut(records, `"Wires"`)
	columns := regexp.MustCompile(`"Column": "(\w+)"`).FindAllStringSubmatch(records, -1)
	if len(columns) < 4 {
		t.Fatalf("columns %v", columns)
	}
	for _, c := range columns {
		if _, ok := answer[c[1]]; !ok && c[1] != "error" { // which the reader of the page has
			t.Errorf("wiki.problems answers no %s", c[1])
		}
	}
}
