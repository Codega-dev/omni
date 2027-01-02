package engine

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"example.com/omni/internal/pluginproto"
)

// TestWikiSearchFeedbackDocument proves that the row the wiki plugin adds fits the table
// of its fragment, and that the answer of a server without the fragment is the one it
// takes for "feedback is unavailable".
func TestWikiSearchFeedbackDocument(t *testing.T) {
	core, fragment := wikiMergedSchema(t)
	raw, err := os.ReadFile(filepath.Join(wikiPluginDir, "search_feedback.go"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("feedbackInsertDoc = `([^`]*)`").FindSubmatch(raw)
	if m == nil {
		t.Fatal("search_feedback.go has no document")
	}
	doc := string(m[1])
	s, err := pluginproto.ConvergeAnnouncedFragment(core, "wiki", fragment)
	if err != nil {
		t.Fatal(err)
	}
	src := &stubSource{rows: map[string][]map[string]any{"WikiSearchFeedback": {}}}
	sch, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	row := map[string]any{}
	for _, f := range regexp.MustCompile("json:\"(\\w+)(?:,omitempty)?\"`").FindAllStringSubmatch(string(raw[:strings.Index(string(raw), "const (")]), -1) {
		row[f[1]] = "x"
	}
	row["kind"], row["userId"] = "unanswered", "7b7f0a39-64f4-4a0b-8f0b-0d7a3f7f0003"
	if len(row) != 8 {
		t.Fatalf("feedbackRow has %d fields: %v", len(row), row)
	}
	if out := wikiDo(t, sch, doc, map[string]any{"input": row}); !strings.Contains(out, `"id"`) {
		t.Errorf("answered %s", out)
	}

	without, err := BuildGraphQLSchema(parseSchema(t, core), &stubSource{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	const want = `Cannot query field "createWikiSearchFeedback"`
	if errs := strings.Join(wikiValidate(t, without, doc), "\n"); !strings.Contains(errs, want) || !strings.Contains(string(raw), want) {
		t.Errorf("without the table: %s", errs)
	}
}
