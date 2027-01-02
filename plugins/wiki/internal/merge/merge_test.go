package merge

import (
	"strings"
	"testing"

	"github.com/ricochet2200/glimmer/editors"
)

const by = "the published page"

func nothing(string, Kind, string) Side { return "" }

func take(s Side) Taken { return func(string, Kind, string) Side { return s } }

func mustPage(t *testing.T, base, draft, published string, taken Taken) Result {
	t.Helper()
	r, err := Page("a.md", []byte(base), []byte(draft), []byte(published), taken, by, 100)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// settled is text with every suggestion accepted, or declined.
func settled(t *testing.T, r Result, accept bool) string {
	t.Helper()
	ed := editors.NewEditorFromSource("t", string(r.Text), editors.MarkdownFlavor{FrontMatter: true})
	if held := ed.LoadReview(editors.Review{Suggestions: r.Suggested}); len(held.Suggestions) > 0 {
		t.Fatalf("suggestions without a place: %+v", held.Suggestions)
	}
	all := editors.Range{Anchor: editors.FirstPosition(ed.Doc), Focus: editors.LastPosition(ed.Doc)}
	if accept {
		ed.AcceptSuggestions(all)
	} else {
		ed.RejectSuggestions(all)
	}
	return ed.Source()
}

// squeezed is text without its last line break and with one blank line at most
// between blocks: the editor writes neither, and an empty paragraph is where the
// text it lost was.
func squeezed(s string) string {
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return strings.TrimSuffix(s, "\n")
}

func TestPage_OneSided(t *testing.T) {
	base := "---\ntitle: A\n---\n\nOne.\n\nTwo.\n\nThree.\n"
	r := mustPage(t, base, strings.Replace(base, "One.", "One, by the draft.", 1),
		strings.Replace(strings.Replace(base, "Three.", "Three, published.", 1), "title: A", "title: A\nweight: 3", 1), nothing)
	if want := "---\ntitle: A\nweight: 3\n---\n\nOne, by the draft.\n\nTwo.\n\nThree, published.\n"; string(r.Text) != want || len(r.Suggested)+len(r.Open) > 0 {
		t.Fatalf("%+v\n%s", r, r.Text)
	}
}

// TestPage_ClashIsASuggestion proves the draft keeps its own text where both
// changed it, and that accepting gives the published text and declining the
// draft's, in every shape a clash takes.
func TestPage_ClashIsASuggestion(t *testing.T) {
	for _, c := range []struct{ name, base, draft, published string }{
		{"reworded", "One.\n\nTwo.\n\nThree.\n", "One.\n\nTwo, drafted.\n\nThree.\n", "One.\n\nTwo, published.\n\nThree.\n"},
		{"draft deleted it", "One.\n\nTwo.\n\nThree.\n", "One.\n\nThree.\n", "One.\n\nTwo, published.\n\nThree.\n"},
		{"published deleted it", "One.\n\nTwo.\n\nThree.\n", "One.\n\nTwo, drafted.\n\nThree.\n", "One.\n\nThree.\n"},
		{"both added at the end", "One.\n", "One.\n\nDrafted.\n", "One.\n\nPublished.\n"},
		{"list item", "- a\n- b\n- c\n", "- a\n- b, drafted\n- c\n", "- a\n- b, published\n- c\n"},
		{"heading", "# A\n\nText.\n", "# Drafted\n\nText.\n", "# Published\n\nText.\n"},
		{"two places", "One.\n\nTwo.\n\nThree.\n", "One d.\n\nTwo.\n\nThree d.\n", "One p.\n\nTwo.\n\nThree p.\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			front := "---\ntitle: A\n---\n\n"
			r := mustPage(t, front+c.base, front+c.draft, front+c.published, nothing)
			if len(r.Open) > 0 {
				t.Fatalf("asks %+v", r.Open)
			}
			if string(r.Text) != front+c.draft {
				t.Errorf("text %q, want the draft's", r.Text)
			}
			if len(r.Suggested) == 0 {
				t.Fatal("no suggestion")
			}
			for _, s := range r.Suggested {
				if s.By != by || s.At != 100 || s.Updated != 100 || s.ID == "" {
					t.Errorf("suggestion %+v", s)
				}
			}
			if got := settled(t, r, true); squeezed(got) != squeezed(front+c.published) {
				t.Errorf("accepted: %q, want %q", got, front+c.published)
			}
			if got := settled(t, r, false); squeezed(got) != squeezed(front+c.draft) {
				t.Errorf("declined: %q, want %q", got, front+c.draft)
			}
		})
	}
}

// TestPage_NotSuggestable proves a clash the editor cannot show is asked about,
// and either answer is carried out whole.
func TestPage_NotSuggestable(t *testing.T) {
	base := "Start.\n\n```\ncode\n```\n\nMiddle.\n\nEnd.\n"
	draft := strings.Replace(base, "code", "drafted", 1)
	published := strings.Replace(strings.Replace(base, "code", "published", 1), "End.", "End, published.", 1)
	r := mustPage(t, base, draft, published, nothing)
	if len(r.Open) != 1 || r.Open[0].Kind != Text || r.Open[0].Draft != "drafted\n" || r.Open[0].Published != "published\n" {
		t.Fatalf("open %+v", r.Open)
	}
	want := strings.Replace(draft, "End.", "End, published.", 1)
	if r = mustPage(t, base, draft, published, take(Draft)); string(r.Text) != want || len(r.Suggested) > 0 {
		t.Errorf("draft taken: %q", r.Text)
	}
	if r = mustPage(t, base, draft, published, take(Published)); string(r.Text) != published || len(r.Suggested) > 0 {
		t.Errorf("published taken: %q", r.Text)
	}
}

func TestPage_Settings(t *testing.T) {
	for _, c := range []struct {
		name, base, draft, published string
		key                          string
		withDraft, withPublished     string
	}{
		{"both set it", "---\ntitle: A\nowner: x\n---\n\nText.\n", "---\ntitle: D\nowner: x\n---\n\nText.\n", "---\ntitle: P\nowner: y\n---\n\nText.\n",
			"title", "---\ntitle: D\nowner: y\n---\n\nText.\n", "---\ntitle: P\nowner: y\n---\n\nText.\n"},
		{"the draft removed it", "---\ntitle: A\nowner: x\n---\nText.\n", "---\ntitle: A\n---\nText.\n", "---\ntitle: A\nowner: y\n---\nText.\n",
			"owner", "---\ntitle: A\n---\nText.\n", "---\ntitle: A\nowner: y\n---\nText.\n"},
		{"it was unpublished", "---\ntitle: A\nowner: x\n---\nText.\n", "---\ntitle: A\nowner: z\n---\nText.\n", "---\ntitle: A\n---\nText.\n",
			"owner", "---\ntitle: A\nowner: z\n---\nText.\n", "---\ntitle: A\n---\nText.\n"},
		{"a list", "---\ntitle: A\nwho:\n  - a\n---\nText.\n", "---\ntitle: A\nwho:\n  - a\n  - d\n---\nText.\n", "---\ntitle: A\nwho:\n  - p\n---\nText.\n",
			"who", "---\ntitle: A\nwho:\n  - a\n  - d\n---\nText.\n", "---\ntitle: A\nwho:\n  - p\n---\nText.\n"},
		{"not YAML", "---\ntitle: A\n---\nText.\n", "---\ntitle: [\n---\nText.\n", "---\ntitle: P\n---\nText.\n",
			"", "---\ntitle: [\n---\nText.\n", "---\ntitle: P\n---\nText.\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := mustPage(t, c.base, c.draft, c.published, nothing)
			if len(r.Open) != 1 || r.Open[0].Kind != Setting || r.Open[0].Key != c.key || r.Open[0].Path != "a.md" {
				t.Fatalf("open %+v", r.Open)
			}
			if r = mustPage(t, c.base, c.draft, c.published, take(Draft)); string(r.Text) != c.withDraft {
				t.Errorf("draft taken: %q", r.Text)
			}
			if r = mustPage(t, c.base, c.draft, c.published, take(Published)); string(r.Text) != c.withPublished {
				t.Errorf("published taken: %q", r.Text)
			}
		})
	}
}
