package pipeline

import (
	"slices"
	"testing"
)

// A hit's anchor has to be the one the page shows for its heading, or the link
// opens the page at its top.
func TestChunkify_AnchorsArePageAnchors(t *testing.T) {
	const page = "Before.\n\n# Tide tables\n\nx\n\n## Über _uns_\n\nx\n\n## mooring_line & `make_all`\n\nx\n\n" +
		"## 🤝 [Welcome](/a_b) **aboard**\n\nx\n\n## ![Anchor](icon:anchor) Ropes &amp; knots\n\nx\n\n## Tide tables ##\n\nx\n\n## 🔥\n\nx\n"
	var got []string
	for _, c := range Chunkify((MarkdownParser{}).Parse([]byte(page)), "", "markdown") {
		got = append(got, c.SectionAnchor)
	}
	want := []string{"", "tide-tables", "über-uns", "mooring_line--make_all", "-welcome-aboard", "ropes--knots", "tide-tables-1", ""}
	if !slices.Equal(got, want) {
		t.Errorf("anchors = %q\nwant      %q", got, want)
	}
}

// The parts of one long section lead to one heading.
func TestChunkify_PartsShareAnAnchor(t *testing.T) {
	long := make([]byte, 0, 3*MaxChunkChars)
	for len(long) < 3*MaxChunkChars {
		long = append(long, "The tide turns.\n\n"...)
	}
	chunks := Chunkify((MarkdownParser{}).Parse(append([]byte("# Tides\n\n"), long...)), "", "markdown")
	if len(chunks) < 2 {
		t.Fatalf("%d chunks, want several", len(chunks))
	}
	for _, c := range chunks {
		if c.SectionAnchor != "tides" {
			t.Errorf("chunk %d: anchor %q", c.ChunkIndex, c.SectionAnchor)
		}
	}
}
