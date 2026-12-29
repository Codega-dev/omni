package wikitree

import (
	"strings"

	"github.com/ricochet2200/glimmer/slidescript"
)

// IsPage reports whether the file at path is a page of the wiki: markdown, or a
// deck of slides (SlideScript, ".ss").
func IsPage(path string) bool {
	return strings.HasSuffix(path, ".md") || IsDeck(path)
}

// IsDeck reports whether the file at path, or the page of a slug, is a deck.
func IsDeck(path string) bool { return strings.HasSuffix(path, slidescript.Extension) }

// File is the path of the page slug: a deck's slug is its path, any other's is
// its path without ".md". It is the inverse of a Page's Slug.
func File(slug string) string {
	if IsDeck(slug) {
		return slug
	}
	return slug + ".md"
}

// Text is what the page says, for search: the body of markdown, and the whole
// file of a deck, whose settings hold its title and description.
func (p *Page) Text() []byte {
	if p.Deck != nil {
		return p.Deck
	}
	return p.Body
}

// deckIndex is the name of a deck that is its folder's page.
const deckIndex = "_index" + slidescript.Extension

// isIndex reports whether the last part of a slug names a folder's page.
func isIndex(last string) bool {
	return last == "_index" || last == "index" || last == deckIndex
}

// heading is the first heading of the page's text, or "". A deck's is on its
// first slide: a "#" in the settings of a slide or in its notes is none.
func (p *Page) heading() string {
	if p.Deck == nil {
		return extractH1(p.Body)
	}
	d, err := slidescript.Parse(string(p.Deck))
	if err != nil || len(d.Slides) == 0 {
		return ""
	}
	if s := d.Slides[0]; s.HasHeading() {
		return slidescript.Preview(s.Lead)
	}
	return ""
}
