package validate

import (
	"strings"
	"testing"
)

// TestParse_EmptyLinkInsideInline proves a link with no text nested in another
// inline node (emphasis, strikethrough, a link's label) is read at its block's
// position, not a panic: one such page must never stop every other page from
// being checked.
func TestParse_EmptyLinkInsideInline(t *testing.T) {
	for _, body := range []string{"*[]()*", "*[](x.md)*", "**[](x.md)**", "text *[](x.md)* more", "~~[](x.md)~~", "- *[](x.md)*", "| a |\n|---|\n| *[](x.md)* |"} {
		p := Parse([]byte("---\ntitle: A\n---\n\n" + body + "\n"))
		if strings.Contains(body, "x.md") && len(p.Links) != 1 {
			t.Errorf("%q: %d links, want 1", body, len(p.Links))
		}
		for _, l := range p.Links {
			if l.Line < 5 {
				t.Errorf("%q: link on line %d, want the body's line", body, l.Line)
			}
		}
	}
}

// FuzzParse proves no page text makes Parse panic.
func FuzzParse(f *testing.F) {
	for _, s := range []string{"*[]()*", "![*[]()*](a.png)", "[a](b.md)", "| *[]()* |\n|---|", "---\ntitle: A\n---\n# H\n[x][y]\n\n[y]: z.md"} {
		f.Add(s)
	}
	f.Fuzz(func(_ *testing.T, s string) { Parse([]byte(s)) })
}
