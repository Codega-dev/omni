package validate

import (
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// Section is a heading of a page. Its section runs to the next heading that is no deeper.
type Section struct {
	// ID is what a link to it names, after '#'.
	ID    string
	Level int
	Title string
	// Start and End are the section's bytes in the source, whole lines.
	Start, End int
}

// Sections lists the headings of src that are not inside another block, such as a quote,
// in order. src is as for Parse. A heading without an anchor is not one of them.
func Sections(src []byte) []Section {
	body := blankFrontMatter(src)
	doc := pageMarkdown.Parser().Parse(text.NewReader(body))
	var out []Section
	eachHeading(doc, body, func(h *ast.Heading, id, title string) {
		if h.Parent() != doc || h.Lines().Len() == 0 {
			return
		}
		start := h.Lines().At(0).Start
		for start > 0 && body[start-1] != '\n' {
			start--
		}
		for i := range out {
			if out[i].End == len(src) && out[i].Level >= h.Level {
				out[i].End = start
			}
		}
		out = append(out, Section{ID: id, Level: h.Level, Title: title, Start: start, End: len(src)})
	})
	return out
}
