package pdf

import (
	"net/url"
	"strings"

	"example.com/omni-plugin-wiki/internal/validate"
)

// sectionDepth is the deepest heading level that Sections offers.
const sectionDepth = 3

// Sections lists the sections of one page that a print can leave out: its headings down
// to the third level, without one that opens the page and only repeats its title.
// markdown has no front matter.
func Sections(title, markdown string) []validate.Section {
	var out []validate.Section
	for i, s := range validate.Sections([]byte(markdown)) {
		if s.Level > sectionDepth || i == 0 && strings.EqualFold(oneLine(s.Title), oneLine(title)) {
			continue
		}
		out = append(out, s)
	}
	return out
}

// Cut is markdown without the sections whose ids are in exclude, each up to the next
// heading that is no deeper. A link on the page to a heading that is gone becomes its
// text. An id the page does not have changes nothing.
func Cut(markdown string, exclude []string) string {
	drop := map[string]bool{}
	for _, id := range exclude {
		drop[strings.TrimPrefix(id, "#")] = true
	}
	var b strings.Builder
	gone := map[string]bool{}
	at := 0
	for _, s := range validate.Sections([]byte(markdown)) {
		if s.Start < at {
			gone[s.ID] = true // in one that is cut already
			continue
		}
		if drop[s.ID] {
			b.WriteString(markdown[at:s.Start])
			gone[s.ID], at = true, s.End
		}
	}
	if len(gone) == 0 {
		return markdown
	}
	b.WriteString(markdown[at:])
	return unlink(b.String(), func(target, _ string) bool {
		id, ok := strings.CutPrefix(strings.TrimSpace(target), "#")
		if decoded, err := url.PathUnescape(id); err == nil {
			id = decoded
		}
		return ok && gone[id]
	})
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }
