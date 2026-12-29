package addition

import (
	"errors"
	"strings"
	"testing"

	"github.com/ricochet2200/glimmer/editors"
)

const guide = "# Guide\n\nIntro paragraph here.\n\n## **Lending**\n\nBooks go out for 3 weeks.\n\n- one\n- two\n\n1. Ask for a card.\n2. Choose a book.\n\n| Item | Weeks |\n| --- | --- |\n| Book | 3 |\n| Film | 1 |\n\nAfter the table.\n"

func TestSuggest(t *testing.T) {
	for name, tc := range map[string]struct {
		change Change
		refuse bool
	}{
		"a paragraph after one":       {change: Change{Anchor: "Intro paragraph here.", New: "A **bold** fact with a [link](/x)."}},
		"a paragraph after a heading": {change: Change{Anchor: "## **Lending**", New: "Lending is free."}},
		"a section at the end":        {change: Change{Anchor: "After the table.", New: "## Returns\n\nBring them back.\n\n- by day\n- by night"}},
		"two paragraphs":              {change: Change{Anchor: "Intro paragraph here.", New: "First.\n\nSecond."}},
		"an item between two":         {change: Change{Anchor: "- one", New: "- one and a half"}},
		"an item after the last":      {change: Change{Anchor: "- two", New: "- three\n- four"}},
		"a step between two":          {change: Change{Anchor: "1. Ask for a card.", New: "2. Show it."}, refuse: true},
		"other words in a sentence":   {change: Change{Operation: Replace, Anchor: "Books go out for 3 weeks.", New: "Books go out for 4 weeks."}},
		"another item":                {change: Change{Operation: Replace, Anchor: "2. Choose a book.", New: "2. Choose a book or a film."}},
		"a bold heading":              {change: Change{Operation: Replace, Anchor: "## **Lending**", New: "## Lending and returns"}},
		"a list after a paragraph":    {change: Change{Anchor: "Intro paragraph here.", New: "- a\n- b"}},
		"a row of a table":            {change: Change{Anchor: "| Book | 3 |", New: "| Map | 2 |"}, refuse: true},
		"a cell of a table":           {change: Change{Operation: Replace, Anchor: "| Film | 1 |", New: "| Film | 2 |"}, refuse: true},
		"code":                        {change: Change{Anchor: "After the table.", New: "```\nx\n```"}, refuse: true},
		"a paragraph below a table":   {change: Change{Anchor: "| Book | 3 |", New: "Films go out for a week."}},
	} {
		t.Run(name, func(t *testing.T) {
			edits, clash, err := Fold(guide, []Change{tc.change})
			if err != nil || len(clash) > 0 || len(edits) != 1 {
				t.Fatalf("Fold: %v %v %v", edits, clash, err)
			}
			sugs, err := Suggest(guide, edits[0], "u1", 7)
			if tc.refuse {
				if !errors.Is(err, ErrNotSuggested) {
					t.Fatalf("err = %v, want ErrNotSuggested", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, s := range sugs {
				if s.By != "u1" || s.At != 7 {
					t.Errorf("a suggestion by %q at %d", s.By, s.At)
				}
			}
			// check has accepted and declined them; here the page they make is the one asked for.
			ed := editors.NewEditorFromSource("t", guide, editors.MarkdownFlavor{})
			ed.LoadReview(editors.Review{Suggestions: sugs})
			for _, s := range sugs {
				ed.AcceptSuggestion(s.ID)
			}
			if want := tc.change.New; !strings.Contains(ed.Source(), strings.Split(want, "\n")[0]) {
				t.Errorf("accepted, the page has no %q:\n%s", want, ed.Source())
			}
		})
	}
}
