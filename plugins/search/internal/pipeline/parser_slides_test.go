package pipeline

import (
	"strings"
	"testing"
)

const tour = `---
title: Harbour tour
description: What a visitor sees from the pier.
---
---
title: Welcome
background: images/pier.png
speaker: |
  Mind the wet planks.
---
# Good morning

We leave at ten.
---
# The **three** stops
|| ### Pier
Boats every hour.
||
Eel stand.
:::node x=40% y=10% width=30%
The light turns twice.
:::
---
Fog closes the pier.
`

// TestSlidesParser proves a deck gives one section for each slide: named, with all its
// text and none of its settings, at its lines, under the deck.
func TestSlidesParser(t *testing.T) {
	chunks := Chunkify(Lookup("slides").Parse([]byte(tour)), "", "slides")
	want := []struct {
		title, anchor, content string
		from, to               int
	}{
		{"Welcome", "slide-1", "# Good morning\n\nWe leave at ten.\n\nMind the wet planks.", 5, 13},
		{"The three stops", "slide-2", "# The **three** stops\n\n### Pier\n\nBoats every hour.\n\nEel stand.\n\nThe light turns twice.", 14, 22},
		{"Slide 3", "slide-3", "Fog closes the pier.", 23, 24},
	}
	if len(chunks) != len(want) {
		t.Fatalf("%d chunks, want %d: %+v", len(chunks), len(want), chunks)
	}
	for i, w := range want {
		c := chunks[i]
		if c.SectionTitle != w.title || c.SectionAnchor != w.anchor || c.Content != w.content || c.StartLine != w.from || c.EndLine != w.to {
			t.Errorf("chunk %d: %q #%s lines %d-%d\n%s", i, c.SectionTitle, c.SectionAnchor, c.StartLine, c.EndLine, c.Content)
		}
		if head := "Harbour tour > " + w.title + "\nWhat a visitor sees from the pier.\n"; !strings.HasPrefix(c.EmbedInput, head) {
			t.Errorf("chunk %d is embedded as\n%s", i, c.EmbedInput)
		}
	}
}

// TestSlidesParser_LongSlide proves a slide over the budget is several chunks of one
// slide: the same anchor, and the slide's own lines, for its text is not the source's.
func TestSlidesParser_LongSlide(t *testing.T) {
	deck := "---\ntitle: T\n---\nShort.\n---\n" + strings.Repeat("The tide turns in the evening.\n\n", 120)
	chunks := Chunkify(Lookup("slides").Parse([]byte(deck)), "", "slides")
	if len(chunks) < 4 {
		t.Fatalf("%d chunks", len(chunks))
	}
	for _, c := range chunks[1:] {
		if c.SectionAnchor != "slide-2" || c.StartLine != 5 || c.EndLine != 244 || len(c.Content) > MaxChunkChars {
			t.Errorf("#%s lines %d-%d, %d bytes", c.SectionAnchor, c.StartLine, c.EndLine, len(c.Content))
		}
	}
}

// TestSlidesParser_NoDeck proves a file that is no deck is still found by its text.
func TestSlidesParser_NoDeck(t *testing.T) {
	got := Lookup("slides").Parse([]byte("# Notes\nThe pier.\n"))
	if len(got) != 1 || got[0].Title != "Notes" || got[0].Content != "The pier." {
		t.Errorf("sections %+v", got)
	}
}
