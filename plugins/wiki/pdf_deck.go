package main

import (
	"context"
	"log"

	"example.com/omni-plugin-wiki/internal/images"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

// withoutDecks takes the decks out of a guide's or a folder's entries: their
// PDF is text on sheets, and a deck prints as slides of its own (wiki.pdf with
// its path). A deck that introduces a section leaves the section's name.
func withoutDecks(entries []pdf.Entry) {
	for i := range entries {
		e := &entries[i]
		if wikitree.IsDeck(e.Place) || wikitree.IsDeck(e.Intro) {
			e.Intro, e.Markdown = "", ""
			if e.Section != "" {
				e.Title = e.Section
			}
		}
	}
}

// deckPictures reads the pictures the deck at file shows, those behind its
// slides too, by the address written in it, as pdfPictures does for pages.
func deckPictures(ctx context.Context, snap *pdfSnapshot, file, deck string) map[string][]byte {
	out := map[string][]byte{}
	for _, shown := range validate.ParseFile(file, []byte(deck)).Images {
		if _, ok := out[shown.Target]; ok {
			continue
		}
		at, err := images.ResolveRef(file, shown.Target)
		if err != nil {
			continue // not a file of the repository
		}
		data, err := snap.read(ctx, at)
		if err != nil {
			log.Printf("wiki: pdf: picture %s: %v", at, err)
			continue
		}
		if len(data) <= images.MaxBytes {
			out[shown.Target] = data
		}
	}
	return out
}
