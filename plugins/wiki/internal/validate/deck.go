package validate

import (
	"regexp"
	"sort"
	"strings"

	"github.com/ricochet2200/glimmer/slidescript"

	"example.com/omni-plugin-wiki/internal/wikitree"
)

// ParseFile reads the page at path: a deck of slides with parseDeck, markdown
// with Parse.
func ParseFile(path string, src []byte) *Parsed {
	if wikitree.IsDeck(path) {
		return parseDeck(string(src))
	}
	return Parse(src)
}

// parseKey names a parse in the engine's cache: the same bytes are read one way
// as a deck and another as markdown.
func parseKey(path, version string) string {
	if wikitree.IsDeck(path) {
		return "deck " + version
	}
	return version
}

// parseDeck reads a deck of slides: the links and images of every slide's text,
// columns and callouts, the pictures behind the slides, and what is wrong with
// the deck itself (slidescript.Check).
//
// **Ensures:** Links and Images are in source order, with positions in src and
// Occurrences counted over the whole deck; a slide's background is an image
// unless it is a colour. A source that is no deck has one problem and nothing
// else. Headings is empty: a slide is reached by its number, not by a heading.
func parseDeck(src string) *Parsed {
	starts := lineStarts([]byte(src))
	p := &Parsed{deck: true}
	for _, pr := range slidescript.Check(src) {
		line, col := position(starts, pr.Span.Start)
		f := Finding{Severity: SeverityWarning, Code: CodeDeckMarkup, Message: pr.Message,
			Anchor: Anchor{Kind: AnchorFile}, Line: line, Column: col}
		if pr.Blocks {
			f.Severity, f.Code = SeverityError, CodeNotADeck
		}
		p.problems = append(p.problems, f)
	}
	deck, err := slidescript.Parse(src)
	if err != nil {
		return p
	}
	for i, s := range slidescript.Locate(src).Slides {
		for _, part := range slideParts(src, s) {
			got := Parse([]byte(part.text))
			p.Links = append(p.Links, part.placed(got.Links, starts)...)
			p.Images = append(p.Images, part.placed(got.Images, starts)...)
		}
		if bg := strings.TrimSpace(deck.Slides[i].Config.Background); bg != "" && !slidescript.IsColor(bg) {
			line, col := position(starts, backgroundAt(src, s))
			p.Images = append(p.Images, Link{Target: bg, Line: line, Col: col})
		}
	}
	number(p.Links)
	number(p.Images)
	return p
}

// deckPart is one run of markdown of a slide, which is drawn by itself: its
// lines and where each starts in the deck.
type deckPart struct {
	text   string
	starts []int
}

func (d *deckPart) add(line string, start int) {
	d.text += line + "\n"
	d.starts = append(d.starts, start)
}

// placed is what was found in the part, with positions in the deck.
func (d *deckPart) placed(found []Link, starts []int) []Link {
	for i := range found {
		if at := found[i].Line - 1; at < len(d.starts) {
			found[i].Line, found[i].Col = position(starts, d.starts[at]+found[i].Col-1)
		}
	}
	return found
}

// slideParts are the parts of the slide s of src: the text before its columns,
// the heading and the text of each column, and each callout.
func slideParts(src string, s slidescript.SlideLayout) []*deckPart {
	lead := &deckPart{}
	parts, text := []*deckPart{lead}, lead
	columns := map[int]int{} // line of the slide -> column
	for _, c := range s.Columns {
		columns[c.HeadingLine] = c.Index
	}
	at := s.Body.Start
	for i, line := range strings.Split(src[s.Body.Start:s.Body.End], "\n") {
		start := at
		at += len(line) + 1
		if s.ElementAt(start) != nil {
			continue
		}
		if c, ok := columns[i]; ok {
			heading := &deckPart{}
			if t, ok := s.Text(slidescript.ColumnHeadingText, c); ok {
				heading.add(src[t.Span.Start:t.Span.End], t.Span.Start)
			}
			text = &deckPart{}
			parts = append(parts, heading, text)
			continue
		}
		text.add(line, start)
	}
	for _, e := range s.Elements {
		if !e.HasBody {
			continue
		}
		callout, at := &deckPart{}, e.BodySpan.Start
		for _, line := range strings.Split(src[e.BodySpan.Start:e.BodySpan.End], "\n") {
			callout.add(line, at)
			at += len(line) + 1
		}
		parts = append(parts, callout)
	}
	return parts
}

var backgroundKey = regexp.MustCompile(`(?m)^[ \t]*background:[ \t]*`)

// backgroundAt is where the background of the slide s is written.
func backgroundAt(src string, s slidescript.SlideLayout) int {
	if s.Config == nil {
		return s.Body.Start
	}
	if m := backgroundKey.FindStringIndex(src[s.Config.Start:s.Config.End]); m != nil {
		return s.Config.Start + m[1]
	}
	return s.Config.Start
}

// number puts links in source order and counts those with the same target.
func number(links []Link) {
	sort.SliceStable(links, func(i, j int) bool {
		if links[i].Line != links[j].Line {
			return links[i].Line < links[j].Line
		}
		return links[i].Col < links[j].Col
	})
	seen := map[string]int{}
	for i := range links {
		links[i].Occurrence = seen[links[i].Target]
		seen[links[i].Target]++
	}
}
