package manifest

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"example.com/omni-plugin-wiki/internal/validate"
)

func TestWikiRead(t *testing.T) {
	files := []string{
		"en/deck/ropes.md", "de/deck/ropes-de.md", "en/deck/Tides.md", "de/taue.md", "en/deck/plan.pdf",
		"books/crew.manifest", "books/safety.manifest", "de/bord.manifest",
	}
	w := NewWiki(validate.Languages{Codes: []string{"en", "de"}}, files)
	text := `#Deck
# On board
$ deck/ropes.md
/deck/tides.md
deck/gone.md
deck/plan.pdf
safety.manifest
gone.manifest
$ deck/ropes.md
somewhere
### Deep
#
`
	lines, problems := w.Read("books/crew.manifest", []byte(text))
	var got []string
	for _, l := range lines {
		got = append(got, fmt.Sprintf("%d %v missing %v", l.Line, l.Files, l.Missing))
	}
	want := []string{
		"1 map[] missing []",
		"3 map[de:de/deck/ropes-de.md en:en/deck/ropes.md] missing []",
		"4 map[en:en/deck/Tides.md] missing [de]",
		"5 map[] missing []",
		"6 map[en:en/deck/plan.pdf] missing []",
		"7 map[:books/safety.manifest] missing []",
		"8 map[] missing []",
		"10 map[] missing []",
	}
	if !slices.Equal(got, want) {
		t.Errorf("lines:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	keys := "1:not_markdown:#Deck 5:not_found:deck/gone.md 8:not_found:gone.manifest 9:second_intro: 10:not_markdown:somewhere 12:section_without_name:"
	if got := strings.Join(problemKeys(problems), " "); got != keys {
		t.Errorf("problems: %s\nwant %s", got, keys)
	}

	// A guide in a language folder is of that language alone.
	lines, problems = w.Read("de/bord.manifest", []byte("taue.md\ndeck/tides.md\n"))
	if len(problems) != 1 || problems[0].Line != 2 || lines[0].Files["de"] != "de/taue.md" || lines[0].Missing != nil {
		t.Errorf("in a language folder: %+v, %+v", lines, problems)
	}
	// Without languages, from the wiki's root.
	if lines, problems = NewWiki(validate.Languages{}, files).Read("books/a.manifest", []byte("de/taue.md\n")); len(problems) != 0 || lines[0].Files[""] != "de/taue.md" {
		t.Errorf("one language: %+v, %+v", lines, problems)
	}
}
