package validate

import (
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ricochet2200/glimmer/canvas"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

// CharPos is one character of a page's printed text, with where it prints.
// It is what the unprintable_character rule reports.
type CharPos struct {
	// Char is the character as the page prints it.
	Char rune
	// Line and Column are 1-based positions in the page's source, front
	// matter included; a display hint only.
	Line, Column int
	// Offset is the byte the character is read at in the page's source.
	Offset int
}

// textBlock is one span of a page's printed prose: a run of source bytes the
// page draws with its own typography. A table cell is one span, a paragraph's
// text one span per source line.
type textBlock struct {
	seg text.Segment
	// line and col are 1-based: where seg starts in the page's source.
	line, col int
	// src is the page's source with the front matter blanked, which seg reads
	// from. Blanking keeps every newline, so a position in it is a position in
	// the page as written.
	src []byte
}

// value is the span as the page prints it.
func (b textBlock) value() []byte { return b.seg.Value(b.src) }

// runes is the span character by character, with the line and column each
// character prints at: a column counts bytes, as the other rules count them.
func (b textBlock) runes(starts []int) []CharPos {
	var out []CharPos
	off, line, col := b.seg.Start, b.line, b.col
	for off < b.seg.Stop {
		r, size := utf8.DecodeRune(b.src[off:])
		out = append(out, CharPos{Char: r, Line: line, Column: col, Offset: off})
		off += size
		line, col = position(starts, off)
	}
	return out
}

// textBlocks reads a page's printed prose: every span of text a page draws
// with its typography, in document order (table cells in row order).
//
// What is not prose is left out: a fenced block, an indented block and an
// inline code span print as the code the author wrote, and so does every byte
// a span is not made of — a link target, an image address, raw HTML, a
// heading's id attribute, a reference definition.
func textBlocks(doc ast.Node, src []byte) []textBlock {
	var out []textBlock
	starts := lineStarts(src)
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch t := n.(type) {
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			return ast.WalkSkipChildren, nil
		case *ast.Text:
			if t.IsRaw() || t.Segment.IsEmpty() {
				// Raw text is code: an inline code span's bytes print as the
				// author wrote them.
				return ast.WalkContinue, nil
			}
			line, col := position(starts, t.Segment.Start)
			out = append(out, textBlock{seg: t.Segment, src: src, line: line, col: col})
		}
		return ast.WalkContinue, nil
	})
	return out
}

// textBlocks is the page's printed prose, as parsed (see textBlocks).
func (p *Parsed) textBlocks() []textBlock {
	return textBlocks(p.doc, p.body)
}

// pageText is the text of a page as it prints: the visible words of every
// block in reading order, one line per source line, with the code, the markup
// and everything that is not on the page left out. It is what the rule asks
// glimmer which characters no bundled font can draw.
func pageText(p *Parsed) string {
	var b strings.Builder
	for _, blk := range p.textBlocks() {
		b.Write(blk.value())
		b.WriteByte('\n')
	}
	return b.String()
}

// textCharacters is the page's text as the rule reads it: one entry per
// character that prints, in reading order, with the line and column it prints
// at. A character inside code is not in it.
func textCharacters(p *Parsed) []CharPos {
	starts := lineStarts(p.body)
	var out []CharPos
	for _, blk := range p.textBlocks() {
		out = append(out, blk.runes(starts)...)
	}
	return out
}

// printableFindings runs the unprintable_character rule over a page: one
// warning for every character of the page's text that no bundled font can
// draw, each at its first place on the page and in reading order.
//
// It is a warning and nothing more: it never counts as an error and never
// blocks a save or a publish. Characters inside code are not read, and a
// character the page has already warned about is not warned about again.
func printableFindings(p *Parsed) []Finding {
	if len(p.textBlocks()) == 0 {
		return nil
	}
	missing := map[rune]bool{}
	for _, r := range canvas.MissingUIGlyphs(pageText(p)) {
		missing[r] = true
	}
	if len(missing) == 0 {
		return nil
	}
	seen := map[rune]bool{}
	var out []Finding
	for _, cp := range textCharacters(p) {
		if !missing[cp.Char] || seen[cp.Char] {
			continue
		}
		seen[cp.Char] = true
		out = append(out, Finding{
			Severity: SeverityWarning, Code: CodeUnprintableCharacter,
			Message: unprintableMessage(cp.Char),
			Anchor:  Anchor{Kind: AnchorText, Key: codePointName(cp.Char)},
			Line:    cp.Line,
			Column:  cp.Column,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Column < out[j].Column
	})
	return out
}

// unprintableMessage is the warning for one character no bundled font can
// draw: it prints as an empty box.
func unprintableMessage(r rune) string {
	return "No font draws " + codePointName(r) + ", so it prints as an empty box."
}

// codePointName names a character the way a warning shows it: U+2714.
func codePointName(r rune) string {
	return "U+" + strings.ToUpper(strconv.FormatInt(int64(r), 16))
}
