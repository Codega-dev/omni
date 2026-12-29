package main

import (
	"strings"
	"testing"
)

// A draft's changes come with the versions of each file on both sides, and
// wiki.page reads the text of either.
func TestDraftDetails_Versions(t *testing.T) {
	s, _ := twoDrafts(t)
	var out draftDetailsOut
	if err := call(asUser("ana@example.com"), s.draftDetails, map[string]any{"draft": "ben-notes"}, &out); err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{}
	for _, c := range out.Changes {
		for side, v := range map[string]string{"new": c.Version, "old": c.OldVersion} {
			if v == "" {
				continue
			}
			var pg struct{ Source string }
			if err := call(asUser("ana@example.com"), s.page, map[string]any{"draft": "ben-notes", "path": c.Path, "version": v}, &pg); err != nil {
				t.Fatal(err)
			}
			texts[side+" "+c.Path] = pg.Source
		}
	}
	if len(texts) != 3 || !strings.Contains(texts["new guides/setup.md"], "Steps.") || texts["old guides/setup.md"] != page("Setup", "") || texts["new notes.md"] != page("Notes", "") {
		t.Errorf("the versions are %q", texts)
	}
}

func TestCommentsText_Mentions(t *testing.T) {
	s, _ := twoDrafts(t)
	const text = "[@Ana Example](user:" + anaID + ") please look at [this](/x)"
	callHandler(t, s.draftComment, map[string]any{"draft": "ben-notes", "comment": text})
	var out draftDetailsOut
	if err := call(asUser("ana@example.com"), s.draftDetails, map[string]any{"draft": "ben-notes"}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Comments[0].Text != text || !strings.HasSuffix(out.CommentsText, ": @Ana Example please look at [this](/x)") {
		t.Errorf("text %q, as one text %q", out.Comments[0].Text, out.CommentsText)
	}
}
