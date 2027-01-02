package main

import (
	"strconv"
	"strings"

	"github.com/ricochet2200/glimmer/slidescript"

	"example.com/omni-plugin-wiki/internal/find"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

// sectionsOf takes a page apart at its headings, and a deck at its slides: a slide is a
// section with its name, and what a reader and a speaker have of it is the text.
//
// **Ensures:** a file that is no deck is read as markdown, as the search index does.
func sectionsOf(p *wikitree.Page) []find.Section {
	src := string(p.Text())
	if p.Deck == nil {
		return find.Sections(src)
	}
	deck, err := slidescript.Parse(src)
	if err != nil {
		return find.Sections(src)
	}
	spans := slidescript.SlideSpans(src)
	out := make([]find.Section, 0, len(deck.Slides))
	for i, s := range deck.Slides {
		title := s.Name(i)
		if h := slidescript.Preview(s.Lead); s.Config.Title == "" && strings.HasPrefix(s.Lead, "#") && h != "" {
			title = h
		}
		text := []string{s.Lead}
		for _, c := range s.Columns {
			text = append(text, c.Heading, c.Body)
		}
		for _, n := range s.Nodes {
			text = append(text, n.Body)
		}
		text = append(text, s.Config.Speaker)
		out = append(out, find.Section{
			Title: title, ID: "slide-" + strconv.Itoa(i+1),
			Line:  1 + strings.Count(src[:spans[i].Start], "\n"),
			Lines: strings.Split(strings.Join(text, "\n"), "\n"),
		})
	}
	return out
}
