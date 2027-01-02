package pipeline

import (
	"strings"

	"gitlab.com/golang-commonmark/markdown"
)

// headingText is what a markdown heading says, without its markup: its anchor is
// made of that, not of the source. A picture says nothing here.
func headingText(source string) string {
	var b strings.Builder
	for _, t := range inlineParser.Parse([]byte("# " + source)) {
		in, ok := t.(*markdown.Inline)
		if !ok {
			continue
		}
		for _, c := range in.Children {
			switch c := c.(type) {
			case *markdown.Text:
				b.WriteString(c.Content)
			case *markdown.CodeInline:
				b.WriteString(c.Content)
			}
		}
	}
	return b.String()
}

// inlineParser reads a heading as a page shows it: HTML is markup, and quotes
// and addresses stay as they are written.
var inlineParser = markdown.New(markdown.HTML(true), markdown.Linkify(false), markdown.Typographer(false))
