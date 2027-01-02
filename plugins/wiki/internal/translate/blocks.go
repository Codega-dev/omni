package translate

import (
	"fmt"
	"regexp"
	"strings"
)

// BlockKind classifies a top-level markdown block. It is deliberately coarse:
// the kinds are the ones a translation must never change a block into, not a
// full CommonMark node taxonomy.
type BlockKind string

const (
	BlockParagraph    BlockKind = "paragraph"
	BlockHeading      BlockKind = "heading"
	BlockList         BlockKind = "list"
	BlockTable        BlockKind = "table"
	BlockCodeFence    BlockKind = "code fence"
	BlockIndentedCode BlockKind = "indented code"
	BlockQuote        BlockKind = "block quote"
	BlockRefDefs      BlockKind = "reference definitions"
	BlockHTML         BlockKind = "html"
	BlockThematic     BlockKind = "thematic break"
)

// Block is one top-level markdown block together with the blank lines that
// separate it from the next one.
//
// Text never begins or ends with a blank line; Sep holds the run of blank lines
// that followed the block verbatim. Keeping the separator on the block is what
// makes a block list losslessly reassemblable (see JoinBlocks), so a document can
// be split, have individual blocks replaced, and be put back together without
// disturbing a single byte of the blocks that were not touched.
type Block struct {
	Kind BlockKind
	Text string
	Sep  string
	// Line is the 1-based line number where Text starts, counted from the start
	// of the body that was split (front matter excluded).
	Line int
}

// Patterns used by SplitBlocks to recognise where one top-level block ends and
// the next begins.
var (
	reBlockFence     = regexp.MustCompile("^ {0,3}(```+|~~~+)(.*)$")
	reBlockHeading   = regexp.MustCompile(`^ {0,3}#{1,6}(\s|$)`)
	reBlockThematic  = regexp.MustCompile(`^ {0,3}((\*[ \t]*){3,}|(-[ \t]*){3,}|(_[ \t]*){3,})$`)
	reBlockSetext    = regexp.MustCompile(`^ {0,3}(=+|-+)[ \t]*$`)
	reBlockQuote     = regexp.MustCompile(`^ {0,3}>`)
	reBlockHTML      = regexp.MustCompile(`^ {0,3}<[A-Za-z!/?]`)
	reBlockListItem  = regexp.MustCompile(`^( {0,3})([*+-]|\d{1,9}[.)])(\s+|$)`)
	reBlockIndented  = regexp.MustCompile(`^( {4,}|\t)\S`)
	reBlockTablePipe = regexp.MustCompile(`^ {0,3}\|`)
	reBlockTableSep  = regexp.MustCompile(`^ {0,3}\|?[ \t]*:?-{1,}:?[ \t]*(\|[ \t]*:?-{1,}:?[ \t]*)*\|?[ \t]*$`)
)

// SplitBlocks splits a markdown body into top-level blocks.
//
// The split is line-based rather than AST-based because the result must be
// byte-exact: blocks are recombined after individual ones are replaced, and a
// round trip through a markdown parser would normalise whitespace, quoting and
// list markers throughout the document.
//
// **Requires:** body is a document body with front matter already removed (see
// SplitMatter); it may be empty.
// **Ensures:** lead + the concatenation of every block's Text and Sep equals body
// exactly; no block's Text is empty or starts or ends with a blank line; fenced
// code blocks are returned whole, including any blank lines inside them.
//
// Example:
//
//	lead, blocks := SplitBlocks(body)
//	blocks[2].Text = translated
//	body = JoinBlocks(lead, blocks)
func SplitBlocks(body string) (lead string, blocks []Block) {
	if body == "" {
		return "", nil
	}
	lines, trailingNewline := splitBodyLines(body)

	i := 0
	for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
		i++
	}
	lead = joinLines(lines[:i], i < len(lines) || trailingNewline)

	for i < len(lines) {
		kind, end := scanBlock(lines, i)
		start := i
		i = end

		sepStart := i
		for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
			i++
		}
		more := i < len(lines)
		blocks = append(blocks, Block{
			Kind: kind,
			Text: joinLines(lines[start:sepStart], true),
			Sep:  joinLines(lines[sepStart:i], more || trailingNewline),
			Line: start + 1,
		})
	}
	// The final block owns the document's trailing newline, or lack of one.
	if n := len(blocks); n > 0 && !trailingNewline && blocks[n-1].Sep == "" {
		blocks[n-1].Text = strings.TrimSuffix(blocks[n-1].Text, "\n")
	}
	return lead, blocks
}

// splitBodyLines splits body into lines, reporting whether it ended with a
// newline so the split can be reversed exactly.
//
// **Requires:** body is non-empty.
// **Ensures:** no returned line contains a newline; trailingNewline is true when
// body ended with one.
func splitBodyLines(body string) (lines []string, trailingNewline bool) {
	trailingNewline = strings.HasSuffix(body, "\n")
	trimmed := body
	if trailingNewline {
		trimmed = body[:len(body)-1]
	}
	return strings.Split(trimmed, "\n"), trailingNewline
}

// joinLines rejoins lines, appending a final newline when terminate is true.
//
// **Requires:** nothing.
// **Ensures:** returns "" for an empty slice regardless of terminate.
func joinLines(lines []string, terminate bool) string {
	if len(lines) == 0 {
		return ""
	}
	s := strings.Join(lines, "\n")
	if terminate {
		s += "\n"
	}
	return s
}

// scanBlock classifies the block starting at lines[start] and returns its kind
// and the index one past its last line.
//
// **Requires:** start < len(lines) and lines[start] is not blank.
// **Ensures:** end > start; lines[start:end] contains no trailing blank line
// except inside a fenced code block, a loose list or an indented code block.
func scanBlock(lines []string, start int) (BlockKind, int) {
	line := lines[start]
	switch {
	case reBlockFence.MatchString(line):
		return BlockCodeFence, scanFence(lines, start)
	case reBlockHeading.MatchString(line):
		return BlockHeading, start + 1
	case reBlockThematic.MatchString(line):
		return BlockThematic, start + 1
	case reBlockQuote.MatchString(line):
		return BlockQuote, scanUntilBlank(lines, start)
	case reBlockListItem.MatchString(line):
		return BlockList, scanList(lines, start)
	case isTableStart(lines, start):
		return BlockTable, scanTable(lines, start)
	case reRefDefLine.MatchString(line):
		return BlockRefDefs, scanRefDefs(lines, start)
	case reBlockHTML.MatchString(line):
		return BlockHTML, scanUntilBlank(lines, start)
	case reBlockIndented.MatchString(line):
		return BlockIndentedCode, scanIndentedCode(lines, start)
	default:
		return scanParagraph(lines, start)
	}
}

// scanFence returns the index one past a fenced code block's closing fence, or
// past the last line when the fence is never closed.
func scanFence(lines []string, start int) int {
	open := reBlockFence.FindStringSubmatch(lines[start])
	marker := open[1][:1]
	width := len(open[1])
	for i := start + 1; i < len(lines); i++ {
		close := reBlockFence.FindStringSubmatch(lines[i])
		if close == nil || strings.TrimSpace(close[2]) != "" {
			continue
		}
		if strings.HasPrefix(close[1], marker) && len(close[1]) >= width {
			return i + 1
		}
	}
	return len(lines)
}

// scanUntilBlank returns the index of the first blank line at or after start+1,
// or len(lines).
func scanUntilBlank(lines []string, start int) int {
	for i := start + 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "" {
			return i
		}
	}
	return len(lines)
}

// scanList returns the index one past a list, keeping a loose list (one with
// blank lines between its items) together as a single block.
func scanList(lines []string, start int) int {
	end := start + 1
	for i := start + 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "" {
			if reBlockFence.MatchString(lines[i]) && !reBlockListItem.MatchString(lines[i]) {
				// A fence flush with the margin ends the list.
				if !strings.HasPrefix(lines[i], " ") && !strings.HasPrefix(lines[i], "\t") {
					break
				}
			}
			end = i + 1
			continue
		}
		// A blank line continues the list only when what follows is another item
		// or content indented under one.
		j := i
		for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
			j++
		}
		if j >= len(lines) {
			break
		}
		if reBlockListItem.MatchString(lines[j]) || reBlockIndented.MatchString(lines[j]) ||
			strings.HasPrefix(lines[j], "  ") {
			continue
		}
		break
	}
	return end
}

// isTableStart reports whether a GFM table begins at lines[start].
func isTableStart(lines []string, start int) bool {
	if start+1 >= len(lines) {
		return false
	}
	if !reBlockTablePipe.MatchString(lines[start]) && !strings.Contains(lines[start], "|") {
		return false
	}
	return reBlockTableSep.MatchString(lines[start+1]) && strings.Contains(lines[start+1], "-")
}

// scanTable returns the index one past the last row of a table.
func scanTable(lines []string, start int) int {
	i := start + 2 // header + separator
	for i < len(lines) && strings.TrimSpace(lines[i]) != "" && strings.Contains(lines[i], "|") {
		i++
	}
	return i
}

// scanRefDefs returns the index one past a run of consecutive link/image
// reference definitions, which are grouped into one block.
func scanRefDefs(lines []string, start int) int {
	i := start + 1
	for i < len(lines) && reRefDefLine.MatchString(lines[i]) {
		i++
	}
	return i
}

// scanIndentedCode returns the index one past an indented code block, including
// blank lines that are followed by more indented content.
func scanIndentedCode(lines []string, start int) int {
	end := start + 1
	for i := start + 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "" {
			continue
		}
		if !reBlockIndented.MatchString(lines[i]) {
			break
		}
		end = i + 1
	}
	return end
}

// scanParagraph returns the kind and end of a paragraph, promoting it to a
// heading when it is closed by a setext underline.
func scanParagraph(lines []string, start int) (BlockKind, int) {
	for i := start + 1; i < len(lines); i++ {
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			return BlockParagraph, i
		}
		if reBlockSetext.MatchString(line) {
			return BlockHeading, i + 1
		}
		if reBlockFence.MatchString(line) || reBlockHeading.MatchString(line) ||
			reBlockThematic.MatchString(line) || reBlockQuote.MatchString(line) ||
			reBlockListItem.MatchString(line) || reBlockHTML.MatchString(line) ||
			isTableStart(lines, i) {
			return BlockParagraph, i
		}
	}
	return BlockParagraph, len(lines)
}

// JoinBlocks reassembles a document body from the parts SplitBlocks returned.
//
// **Requires:** lead and blocks come from SplitBlocks, with only Text values
// replaced.
// **Ensures:** JoinBlocks(SplitBlocks(body)) == body for every body.
func JoinBlocks(lead string, blocks []Block) string {
	var sb strings.Builder
	sb.WriteString(lead)
	for _, b := range blocks {
		sb.WriteString(b.Text)
		sb.WriteString(b.Sep)
	}
	return sb.String()
}

// signature is what a translation must keep of a block: everything but its words.
type signature struct {
	Kind BlockKind
	// Level is the heading level (1-6), or 0 for other kinds.
	Level int
	// Marker is the list bullet or ordered-list punctuation, or a code fence's
	// info string — the parts of a block's syntax that carry meaning.
	Marker string
	// Items counts list items, table body rows, or reference definitions.
	Items int
	// Columns counts a table's columns.
	Columns int
	// QuoteDepth is the greatest '>' nesting depth in a block quote.
	QuoteDepth int
	// Links, Images and Markers count inline constructs whose loss would
	// silently drop content or a kept span.
	Links   int
	Images  int
	Markers int
}

// Patterns used to fingerprint the inline constructs inside a block.
var (
	// The trailing [(\[] takes an address or a label, for ![alt](url) and ![alt][ref]
	// are the same image. A bracket escaped in the alt text does not end it.
	reSigImage   = regexp.MustCompile(`!\[(?:[^\]\\]|\\.)*\][(\[]`)
	reSigLink    = regexp.MustCompile(`(^|[^!])\[[^\]]*\][(\[]`)
	reSigHeading = regexp.MustCompile(`^ {0,3}(#{1,6})`)
)

// signatureOf is b's signature. Two blocks that differ only in their prose have the same.
func signatureOf(b Block) signature {
	sig := signature{
		Kind:    b.Kind,
		Links:   len(reSigLink.FindAllString(b.Text, -1)),
		Images:  len(reSigImage.FindAllString(b.Text, -1)),
		Markers: len(markerRe.FindAllString(b.Text, -1)),
	}
	lines := strings.Split(strings.TrimRight(b.Text, "\n"), "\n")
	switch b.Kind {
	case BlockHeading:
		if m := reSigHeading.FindStringSubmatch(lines[0]); m != nil {
			sig.Level = len(m[1])
		} else {
			sig.Level = 1 // setext: level is carried by the underline, not the text
			if len(lines) > 1 && strings.HasPrefix(strings.TrimSpace(lines[len(lines)-1]), "-") {
				sig.Level = 2
			}
		}
	case BlockList:
		for _, line := range lines {
			if m := reBlockListItem.FindStringSubmatch(line); m != nil {
				sig.Items++
				if sig.Marker == "" {
					sig.Marker = normalizeListMarker(m[2])
				}
			}
		}
	case BlockTable:
		sig.Columns = len(splitTableRow(lines[0]))
		sig.Items = len(lines) - 2 // header and separator are not body rows
	case BlockCodeFence:
		if m := reBlockFence.FindStringSubmatch(lines[0]); m != nil {
			sig.Marker = strings.TrimSpace(m[2])
		}
	case BlockQuote:
		for _, line := range lines {
			depth := 0
			for _, r := range strings.TrimLeft(line, " \t") {
				if r == '>' {
					depth++
					continue
				}
				if r != ' ' && r != '\t' {
					break
				}
			}
			if depth > sig.QuoteDepth {
				sig.QuoteDepth = depth
			}
		}
	case BlockRefDefs:
		sig.Items = len(lines)
	}
	return sig
}

// normalizeListMarker reduces a list item marker to the distinction that matters:
// which bullet character, or that the list is ordered and with which punctuation.
func normalizeListMarker(marker string) string {
	switch {
	case strings.HasSuffix(marker, "."):
		return "n."
	case strings.HasSuffix(marker, ")"):
		return "n)"
	default:
		return marker
	}
}

// withoutMarkers leaves the markers out, for two finished pages: one left there is
// reported by checkMarkers, which says what it means.
func (s signature) withoutMarkers() signature {
	s.Markers = 0
	return s
}

// diff says how other departs from s, a message each; nil when they are equal.
func (s signature) diff(other signature) []string {
	var out []string
	add := func(what string, want, got any) {
		out = append(out, fmt.Sprintf("%s changed from %v to %v", what, want, got))
	}
	if s.Kind != other.Kind {
		add("block kind", s.Kind, other.Kind)
		return out // once the kind differs the rest is noise
	}
	if s.Level != other.Level {
		add("heading level", s.Level, other.Level)
	}
	if s.Marker != other.Marker {
		add("marker", quoteOrNone(s.Marker), quoteOrNone(other.Marker))
	}
	if s.Items != other.Items {
		add("item count", s.Items, other.Items)
	}
	if s.Columns != other.Columns {
		add("table columns", s.Columns, other.Columns)
	}
	if s.QuoteDepth != other.QuoteDepth {
		add("quote nesting", s.QuoteDepth, other.QuoteDepth)
	}
	if s.Links != other.Links {
		add("link count", s.Links, other.Links)
	}
	if s.Images != other.Images {
		add("image count", s.Images, other.Images)
	}
	if s.Markers != other.Markers {
		add("number of kept spans", s.Markers, other.Markers)
	}
	return out
}

// quoteOrNone renders a marker for a Diff message.
func quoteOrNone(s string) string {
	if s == "" {
		return "none"
	}
	return `"` + s + `"`
}

// splitTableRow is the cells of a table row, with "\|" as the text it stands for.
func splitTableRow(row string) []string {
	const held = "\x00"
	row = strings.ReplaceAll(strings.TrimSpace(row), `\|`, held)
	cells := strings.Split(strings.TrimSuffix(strings.TrimPrefix(row, "|"), "|"), "|")
	for i, c := range cells {
		cells[i] = strings.TrimSpace(strings.ReplaceAll(c, held, "|"))
	}
	return cells
}
