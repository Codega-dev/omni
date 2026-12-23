package validate

import (
	"bytes"
	"sort"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"

	"example.com/omni-plugin-wiki/internal/frontmatter"
)

// Link is one inline or reference link of a page, or (in Parsed.Images) one
// image. Autolinks, raw HTML and anything inside code are neither.
type Link struct {
	// Target is the destination as the document holds it, trimmed: a
	// reference link counts by its resolved destination, and angle brackets
	// and backslash escapes are already gone.
	Target string
	// Text is the link's visible text.
	Text string
	// Line and Col are 1-based; a display hint only.
	Line, Col int
	// Occurrence is the 0-based index among this page's links with the same
	// Target, in document order (table cells in row order).
	Occurrence int
}

// Parsed is what the rules need to know about one page's source.
type Parsed struct {
	Links []Link
	// Images are the page's images, in document order. Target is the
	// destination as the document holds it; Text is the alt text;
	// Occurrence counts among images only.
	Images []Link
	// meta is the page's front matter, nil when it has none.
	meta *metaDoc
	// Headings maps each heading id the page renders with to the heading's
	// visible text.
	Headings map[string]string
	// doc is the page's syntax tree and body the source it was parsed from:
	// the front matter blanked, every newline kept, so a position in it is a
	// position in the page as written. The printable-character rule reads the
	// tree; the other rules read the fields above.
	doc  ast.Node
	body []byte
}

// pageMarkdown is the converter pages are parsed with: GFM tables and
// strikethrough, automatic heading ids and {#id} attributes, so link
// extraction and heading ids agree with how a page renders.
var pageMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.TaskList),
	goldmark.WithParserOptions(parser.WithAutoHeadingID(), parser.WithAttribute()),
)

// Parse extracts the links and heading ids of a page's source.
//
// **Requires:** src is a markdown file, optionally with a YAML front matter
// block.
// **Ensures:** Links are in document order with 0-based Occurrences; code
// spans and blocks hold none; Line is relative to src, front matter
// included; Headings holds every id the page renders with.
func Parse(src []byte) *Parsed {
	body := blankFrontMatter(src)
	doc := pageMarkdown.Parser().Parse(text.NewReader(body))

	p := &Parsed{Headings: headingIDs(doc, body), meta: parseMeta(src), doc: doc, body: body}
	starts := lineStarts(src)
	seen := map[string]int{}
	seenImg := map[string]int{}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if img, ok := n.(*ast.Image); ok && entering {
			target := strings.TrimSpace(string(img.Destination))
			off := linkOffset(img, body)
			if off > 0 && body[off-1] == '!' {
				off-- // the image starts at its "!"
			}
			line, col := position(starts, off)
			p.Images = append(p.Images, Link{
				Target: target, Text: plainText(img, body), Line: line, Col: col,
				Occurrence: seenImg[target],
			})
			seenImg[target]++
			return ast.WalkContinue, nil
		}
		l, ok := n.(*ast.Link)
		if !ok || !entering {
			return ast.WalkContinue, nil
		}
		target := strings.TrimSpace(string(l.Destination))
		off := linkOffset(l, body)
		line, col := position(starts, off)
		p.Links = append(p.Links, Link{
			Target:     target,
			Text:       plainText(l, body),
			Line:       line,
			Col:        col,
			Occurrence: seen[target],
		})
		seen[target]++
		return ast.WalkContinue, nil
	})
	return p
}

// blankFrontMatter replaces the front matter block with spaces, keeping every
// newline, so the block neither parses as content nor shifts a line number.
func blankFrontMatter(src []byte) []byte {
	parts, ok := frontmatter.Split(src)
	if !ok {
		return src
	}
	n := len(parts.BOM) + len(parts.Block)
	out := bytes.Clone(src)
	for i := 0; i < n; i++ {
		if out[i] != '\n' {
			out[i] = ' '
		}
	}
	return out
}

// headingIDs reads the id goldmark gave every heading.
//
// This is the one place heading ids come from: the rule that turns a heading
// into an anchor lives in goldmark's auto ids plus {#id} attributes, and a
// change to it (or to the renderer's) is made here.
func headingIDs(doc ast.Node, src []byte) map[string]string {
	ids := map[string]string{}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		h, ok := n.(*ast.Heading)
		if !ok || !entering {
			return ast.WalkContinue, nil
		}
		v, ok := h.AttributeString("id")
		if !ok {
			return ast.WalkContinue, nil
		}
		id, ok := v.([]byte)
		if !ok || len(id) == 0 {
			return ast.WalkContinue, nil
		}
		ids[string(id)] = plainText(h, src)
		return ast.WalkContinue, nil
	})
	return ids
}

// plainText is the visible text under n, without markup.
func plainText(n ast.Node, src []byte) string {
	var b strings.Builder
	_ = ast.Walk(n, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch t := c.(type) {
		case *ast.Text:
			b.Write(t.Segment.Value(src))
		case *ast.String:
			b.Write(t.Value)
		}
		return ast.WalkContinue, nil
	})
	return strings.TrimSpace(b.String())
}

// linkOffset is a byte offset at (or just after) the link's opening bracket:
// from its first text run, else from the block holding it.
func linkOffset(l ast.Node, src []byte) int {
	var first = -1
	_ = ast.Walk(l, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
		if t, ok := c.(*ast.Text); ok && entering && first < 0 {
			first = t.Segment.Start
			return ast.WalkStop, nil
		}
		return ast.WalkContinue, nil
	})
	if first >= 0 {
		if i := bytes.LastIndexByte(src[:first], '['); i >= 0 {
			return i
		}
		return first
	}
	for p := l.Parent(); p != nil; p = p.Parent() {
		if p.Type() == ast.TypeInline {
			continue // only a block has lines; Lines panics on an inline node
		}
		if lines := p.Lines(); lines != nil && lines.Len() > 0 {
			return lines.At(0).Start
		}
	}
	return 0
}

func lineStarts(src []byte) []int {
	starts := []int{0}
	for i, b := range src {
		if b == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// position turns a byte offset into a 1-based line and column.
func position(starts []int, off int) (line, col int) {
	i := sort.Search(len(starts), func(i int) bool { return starts[i] > off }) - 1
	if i < 0 {
		i = 0
	}
	return i + 1, off - starts[i] + 1
}
