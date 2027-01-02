package pipeline

import (
	"strconv"
	"strings"

	"github.com/ricochet2200/glimmer/slidescript"
)

// SlidesParser extracts one section per slide of a SlideScript deck: the
// slide's name, and its text as a reader and a speaker have it, which is the
// text before the columns, the columns with their headings, the callouts and
// the speaker's notes, without the settings and the fences around them.
//
// The deck's title is the section's parent and its description leads the embed
// input, so a slide that only says "Three stops" is found as part of what it is
// in. A section's Anchor is "slide-N", counted from 1, and its lines are those
// of the whole slide.
//
// A file that is no deck is read as markdown, so its text is still found.
type SlidesParser struct{}

func (SlidesParser) Parse(content []byte) []Section {
	src := string(content)
	deck, err := slidescript.Parse(src)
	if err != nil {
		return MarkdownParser{}.Parse(content)
	}
	var parents []string
	if t := strings.TrimSpace(deck.Config.Title); t != "" {
		parents = []string{t}
	}
	spans := slidescript.SlideSpans(src)
	out := make([]Section, 0, len(deck.Slides))
	for i, s := range deck.Slides {
		name := slideName(s, i)
		text := slideText(s)
		if text == "" {
			text = name
		}
		out = append(out, Section{
			Level:     1,
			Parents:   parents,
			Title:     name,
			Content:   text,
			StartLine: 1 + strings.Count(src[:spans[i].Start], "\n"),
			EndLine:   1 + strings.Count(strings.TrimRight(src[:spans[i].End], "\r\n"), "\n"),
			Kind:      "slide",
			EmbedText: deck.Config.Description,
			Anchor:    "slide-" + strconv.Itoa(i+1),
		})
	}
	return out
}

// slideName is the slide's title, else its heading, else "Slide N".
func slideName(s slidescript.Slide, i int) string {
	if s.Config.Title == "" && s.HasHeading() {
		if h := slidescript.Preview(s.Lead); h != "" {
			return h
		}
	}
	return s.Name(i)
}

// slideText is the slide's text as markdown, "" for a slide of pictures drawn
// by its settings alone.
func slideText(s slidescript.Slide) string {
	parts := []string{s.Lead}
	for _, c := range s.Columns {
		if c.Heading != "" {
			parts = append(parts, strings.Repeat("#", c.Level)+" "+c.Heading)
		}
		parts = append(parts, c.Body)
	}
	for _, n := range s.Nodes {
		parts = append(parts, n.Body)
	}
	parts = append(parts, s.Config.Speaker)
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n\n")
}
