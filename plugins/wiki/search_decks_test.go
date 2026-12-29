package main

import (
	"testing"

	"example.com/omni-plugin-wiki/internal/wikitree"
)

// A deck is found by its slides, each with the address of one.
func TestSearch_DeckBySlides(t *testing.T) {
	p, err := wikitree.ParsePage("talks/tour.ss", []byte(tourDeck))
	if err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]foundSection{
		"everybody": {Title: "Welcome", Anchor: "slide-1"},
		"prices":    {Title: "Stops", Anchor: "slide-2"},
	} {
		hits, _, err := byWord([]*wikitree.Page{p}, query)
		if err != nil || len(hits) != 1 || len(hits[0].Sections) != 1 {
			t.Fatalf("%s: %+v, %v", query, hits, err)
		}
		if got := hits[0].Sections[0]; got.Title != want.Title || got.Anchor != want.Anchor || got.Excerpt == "" {
			t.Errorf("%s: %+v", query, got)
		}
	}
}
