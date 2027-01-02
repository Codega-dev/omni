package pdf

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

const tourDeck = `---
title: Harbour tour
---
---
title: Welcome
background: "#0a2540"
speaker: Only for the speaker.
---
# Good morning

Read [the prices](https://market.example/prices), then [the end](#slide-3) or [the tides](/tides).
---
## Three stops
|| ### Pier
![The pier](pier.png)
|| ### Market
| Day | Opens |
| --- | --- |
| Friday | eight |
---
title: Look closer
background: pier.png
---
:::node x=10% y=10% width=30%
Always here
:::
:::node x=50% y=50% width=30% step=2
Shown last
:::
`

// TestBuildDeck proves a deck is a 16:9 sheet for each slide with text that can be
// selected, links that work, its pictures and every callout, and nothing of a printed
// page: no cover, footer or speaker notes.
func TestBuildDeck(t *testing.T) {
	doc := ferryDoc(t)
	doc.Title, doc.Deck, doc.Images = "Harbour tour", tourDeck, map[string][]byte{"pier.png": testPNG(t)}
	raw := build(t, doc)
	if name := os.Getenv("DECK_PDF"); name != "" {
		_ = os.WriteFile(name, raw, 0o600)
	}
	if n := strings.Count(string(raw), "/Type /Page /Parent "); n != 3 {
		t.Errorf("%d sheets, want 3", n)
	}
	if n := strings.Count(string(raw), "/MediaBox [0 0 960 540]"); n == 0 {
		t.Error("the sheets are not 13.33 by 7.5 inches")
	}
	got := read(t, raw)
	for _, want := range []string{"Good morning", "Three stops", "Pier", "Friday", "eight", "Always here", "Shown last"} {
		if !strings.Contains(got.text, want) {
			t.Errorf("text lacks %q", want)
		}
	}
	for _, not := range []string{"Harbour Ferry", "Only for the speaker", "Page 1", "lower the ramp"} {
		if strings.Contains(got.text, not) {
			t.Errorf("the slides say %q", not)
		}
	}
	if !slices.Equal(got.uris, []string{"https://market.example/prices"}) || !slices.Contains(got.dests, "#slide-3") || got.images != 1 {
		t.Errorf("web links %q, links %q, %d pictures", got.uris, got.dests, got.images)
	}
	if want := []string{"Welcome", "Slide 2", "Look closer"}; !slices.Equal(got.marks, want) {
		t.Errorf("bookmarks %q, want %q", got.marks, want)
	}
	if string(build(t, doc)) != string(raw) {
		t.Error("two drawings of one deck differ")
	}

	doc.Images = nil
	if got := read(t, build(t, doc)); !strings.Contains(got.text, "The pier") {
		t.Error("a missing picture leaves no alternative text")
	}

	doc.Deck = "---\ntitle: Empty\n---\n"
	if _, err := Build(doc); !errors.Is(err, errNoSlides) {
		t.Errorf("a deck without slides: %v", err)
	}
}
