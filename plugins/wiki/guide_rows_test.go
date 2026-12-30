package main

import (
	"strings"
	"testing"

	"example.com/omni/plugin"
)

func TestGuideRows(t *testing.T) {
	guides := []guideRow{{Path: "crew.manifest", Title: "Crew", Problems: 1}, {Path: "watch.manifest", Title: "Watch"}}
	for name, c := range map[string]struct {
		guides []guideRow
		draft  string
		edit   bool
		note   string
		may    bool
	}{
		"published":             {guides, "", true, "Open a draft to change one.", false},
		"in a draft":            {guides, "d", true, "", true},
		"none":                  {nil, "", true, "There is no guide. Open", false},
		"none yet, in a draft":  {nil, "d", true, "There is no guide yet.", true},
		"for a reader":          {guides, "", false, "", false},
		"a draft, for a reader": {guides, "d", false, "", false},
		"none, for a reader":    {nil, "d", false, "There is no guide.", false},
	} {
		got := guideRows(c.guides, c.draft, c.edit, plugin.Window{})
		if !strings.HasPrefix(got.Note, c.note) || c.note == "" && got.Note != "" || got.May != c.may || got.Listed != (len(c.guides) > 0) || got.Total != len(c.guides) {
			t.Errorf("%s: %+v", name, got)
		}
		if got.Listed && (got.Rows.Rows[0].Record["problems"] != "1 problem" || got.Rows.Rows[1].Record["problems"] != nil || (got.Rows.Rows[0].Record["delete"] != nil) != c.may) {
			t.Errorf("%s: rows %+v", name, got.Rows.Rows)
		}
	}
}

// A new guide is empty, beside the others, and has a page of its own in the default
// language that is named after the title.
func TestGuide_Create(t *testing.T) {
	s, r := editedGuides(t, nil)
	draft := answer[manyOut](t, s.saveMany, map[string]any{"message": "x", "draft_name": "work", "files": []any{
		map[string]any{"path": "books/other.manifest", "source": "", "base_version": ""}}}).Draft
	type made struct{ Draft, Path string }
	got := answer[made](t, s.guideCreate, map[string]any{"draft": draft, "title": "  Night: the   watch "})
	if got != (made{draft, "books/night-the-watch.manifest"}) {
		t.Fatalf("made %+v", got)
	}
	tree := r.tree(draft)
	if text, there := tree[got.Path]; !there || text != "" {
		t.Errorf("the guide: %q, %v", text, there)
	}
	if text := tree["en/night-the-watch.md"]; !strings.HasPrefix(text, "---\ntitle: \"Night: the watch\"\n") || !strings.HasSuffix(text, "---\n\n") {
		t.Errorf("its page: %q", text)
	}
	if again := answer[made](t, s.guideCreate, map[string]any{"draft": draft, "title": "Night: the watch"}); again.Path != "books/night-the-watch-2.manifest" {
		t.Errorf("a second one of the name: %+v", again)
	}
	for _, bad := range []map[string]any{{"title": "Lost"}, {"draft": draft, "title": " "}, {"draft": "gone", "title": "Lost"}} {
		if err := call(as(cam), s.guideCreate, bad, nil); err == nil {
			t.Errorf("%v: no error", bad)
		}
	}
}

func TestYAMLLine(t *testing.T) {
	for in, want := range map[string]string{"Crew book": "Crew book", "Rope & knots": "Rope & knots", "Übung 2": "Übung 2", "yes": `"yes"`, "a: b": `"a: b"`, "# 1": `"# 1"`, "7": `"7"`} {
		if got := yamlLine(in); got != want {
			t.Errorf("%s: %s, want %s", in, got, want)
		}
	}
}
