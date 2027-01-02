package pipeline

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ricochet2200/glimmer/anchors"
	"github.com/tmc/langchaingo/textsplitter"
)

const (
	// MaxChunkChars is the maximum character length of a chunk's Content.
	// Sections shorter than this are a single chunk; longer sections are
	// split at sentence boundaries.
	MaxChunkChars = 1500

	// OverlapChars is the number of characters carried over from the end of
	// one sub-chunk into the beginning of the next when a section must be
	// split. Maintains context across hard splits.
	OverlapChars = 150

	// EmbedBudgetChars caps a chunk's EmbedInput. The embedder's model
	// accepts far longer input (8192 tokens); this is a budget for index
	// sweeps, not a model limit. The budget is why EmbedText (doc comment +
	// signature) leads the embed input: whatever the cap truncates, the
	// dense part survives.
	//
	// Transformer activation memory grows with the square of the sequence
	// length, so this looks like a memory lever. Measured, it is not: with
	// ONNX Runtime's arena disabled the scratch is returned after every
	// inference, and steady-state RSS came out the same at 2000 as at 4000
	// (387 MB vs 460 MB — inside the noise). Halving it only cost embedding
	// context. Change the arena setting, not this, to move memory.
	EmbedBudgetChars = 4000
)

// Chunk is a single unit ready for embedding and indexing.
type Chunk struct {
	// Content is the display and BM25 text: the section slice itself, with
	// no prefix baked in. This is what a caller reading a search hit sees.
	Content string

	// EmbedInput is the text sent to the embedder: context description +
	// breadcrumb prefix + the section's EmbedText head (when set) + this
	// chunk's content (markdownWords of it for markdown), capped at EmbedBudgetChars on a rune boundary.
	EmbedInput string

	// Provenance for the stored chunk and the result returned to callers.
	SectionTitle   string
	SectionParents []string
	SectionAnchor  string // Section.Anchor, else the heading's anchor on its page (package anchors); empty when Level == 0
	SectionLevel   int
	ChunkIndex     int // 0-based index across all chunks for this document

	// StartLine/EndLine are the 1-based inclusive source lines this chunk's
	// Content covers; 0 = unknown. Sub-chunks of a split section carry
	// their own sub-range (overlap makes adjacent ranges overlap too).
	StartLine int
	EndLine   int

	// Kind/Symbol/Receiver copy the section's code metadata (see Section).
	Kind     string
	Symbol   string
	Receiver string
}

// Chunkify converts parsed sections into indexable chunks. contextDesc is
// the document-level context string the producer supplied; it is prepended
// to every chunk's EmbedInput (never to Content). sourceType selects the
// splitter for oversize sections: "markdown" and "slides" go through langchaingo's
// CommonMark-aware splitter (fences, tables split per-row with the header
// repeated, lists, quotes), everything else uses the built-in
// structure-aware splitter below, which keeps exact byte offsets for code.
// Sections within budget are always a single chunk either way.
func Chunkify(sections []Section, contextDesc, sourceType string) []Chunk {
	var out []Chunk
	idx := 0
	var names anchors.Namer
	for _, sec := range sections {
		at := ""
		if sec.Level > 0 {
			title := sec.Title
			if sec.Kind == "heading" {
				title = headingText(title)
			}
			at = names.Name(title)
		}
		if sec.Anchor != "" {
			at = sec.Anchor
		}

		prefix := buildPrefix(contextDesc, sec)
		head := ""
		if sec.EmbedText != "" {
			head = strings.TrimSpace(sec.EmbedText) + "\n"
		}
		for _, part := range splitSectionFor(sec, sourceType) {
			if sec.Anchor != "" {
				part.startLine, part.endLine = sec.StartLine, sec.EndLine
			}
			words := part.text
			if sourceType == "markdown" || sourceType == "slides" {
				words = markdownWords(words)
			}
			out = append(out, Chunk{
				Content:        part.text,
				EmbedInput:     capRunes(prefix+head+words, EmbedBudgetChars),
				SectionTitle:   sec.Title,
				SectionParents: sec.Parents,
				SectionAnchor:  at,
				SectionLevel:   sec.Level,
				ChunkIndex:     idx,
				StartLine:      part.startLine,
				EndLine:        part.endLine,
				Kind:           sec.Kind,
				Symbol:         sec.Symbol,
				Receiver:       sec.Receiver,
			})
			idx++
		}
	}
	return out
}

// buildPrefix assembles the context description and breadcrumb header that
// every chunk in this section shares.
func buildPrefix(contextDesc string, sec Section) string {
	var sb strings.Builder
	if contextDesc != "" {
		sb.WriteString(contextDesc)
		sb.WriteByte('\n')
	}
	if sec.Level > 0 {
		// Emit "H1 title > H2 title > H3 title"
		for _, p := range sec.Parents {
			sb.WriteString(p)
			sb.WriteString(" > ")
		}
		sb.WriteString(sec.Title)
		sb.WriteByte('\n')
	}
	return sb.String()
}

// piece is one sub-chunk of a section: its text plus the 1-based source
// line range the text covers (0/0 when the section has no line info).
type piece struct {
	text      string
	startLine int
	endLine   int
}

// splitSectionFor splits one section, routing markdown through the
// CommonMark-aware library splitter and everything else through the
// built-in offset-exact splitter.
func splitSectionFor(sec Section, sourceType string) []piece {
	trimmed := strings.TrimSpace(sec.Content)
	if len(trimmed) <= MaxChunkChars {
		return unsplit(sec)
	}
	if sourceType == "markdown" || sourceType == "slides" {
		if parts, ok := splitMarkdownSection(sec, trimmed); ok {
			return parts
		}
		// The library splitter failed or produced nothing usable: fall
		// through to the built-in splitter rather than dropping the section.
	}
	return splitSection(sec)
}

// unsplit covers a within-budget section with its own range rather than a
// re-derived one (see splitSection).
func unsplit(sec Section) []piece {
	return []piece{{text: strings.TrimSpace(sec.Content), startLine: sec.StartLine, endLine: sec.EndLine}}
}

// markdownSplitter is the shared library splitter for prose: real
// CommonMark structure (fences kept whole, table rows carry their header,
// lists and quotes understood), byte-count budgets matching the pipeline's
// historical MaxChunkChars semantics, overlap for re-split paragraphs.
// Heading hierarchy stays off so Content keeps the pipeline's contract —
// titles live in provenance fields and the EmbedInput breadcrumb, never
// baked into display text.
var markdownSplitter = textsplitter.NewMarkdownTextSplitter( //nolint:gochecknoglobals
	textsplitter.WithChunkSize(MaxChunkChars),
	textsplitter.WithChunkOverlap(OverlapChars),
	textsplitter.WithCodeBlocks(true),
	textsplitter.WithReferenceLinks(true),
	textsplitter.WithJoinTableRows(true),
	textsplitter.WithLenFunc(func(s string) int { return len(s) }),
)

// splitMarkdownSection splits an oversize markdown section with the library
// splitter, then maps each chunk back to source line ranges by sequential
// cursor search (monotonic by construction) and extends every non-first
// chunk backward to a clean sentence/block boundary for overlap. It reports
// false when the library fails, so the caller falls back.
func splitMarkdownSection(sec Section, trimmed string) ([]piece, bool) {
	texts, err := markdownSplitter.SplitText(trimmed)
	if err != nil || len(texts) == 0 {
		return nil, false
	}
	baseLine := sec.StartLine
	if baseLine > 0 {
		lead := sec.Content[:strings.Index(sec.Content, trimmed)]
		baseLine += strings.Count(lead, "\n")
	}
	linesAt := func(start, end int) (int, int) {
		if baseLine == 0 {
			return 0, 0
		}
		s := baseLine + strings.Count(trimmed[:start], "\n")
		return s, s + strings.Count(trimmed[start:end], "\n")
	}
	parts := make([]piece, 0, len(texts))
	cursor := 0
	for _, t := range texts {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		start, end := locateChunk(trimmed, cursor, t)
		s, e := linesAt(start, end)
		parts = append(parts, piece{text: t, startLine: s, endLine: e})
		// Advance past this chunk's raw span so repeated text maps to
		// later occurrences, keeping ranges monotonic.
		if end > cursor {
			cursor = end
		}
	}
	if len(parts) == 0 {
		return nil, false
	}
	// Overlap: extend each non-first chunk backward to a clean boundary,
	// clamped so no chunk exceeds the budget.
	return extendOverlap(trimmed, parts, linesAt), true
}

// locateChunk maps a library chunk back to a source span. The splitter
// normalizes some markup (table separators, emphasis, reference links), so
// a whole-text hit can miss: fall back to anchoring on the chunk's first
// distinctive line, then to a span at the cursor. Never fails — the worst
// case is an approximate range, never a dropped chunk.
func locateChunk(trimmed string, cursor int, text string) (start, end int) {
	if cursor > len(trimmed) {
		cursor = len(trimmed)
	}
	cands := []string{text}
	if nl := strings.IndexByte(text, '\n'); nl >= 0 {
		cands = append(cands, text[nl+1:])
	}
	for _, cand := range cands {
		if cand == "" {
			continue
		}
		if rel := strings.Index(trimmed[cursor:], cand); rel >= 0 {
			return cursor + rel, cursor + rel + len(cand)
		}
		if line := firstLongLine(cand); line != "" {
			if rel := strings.Index(trimmed[cursor:], line); rel >= 0 {
				s := cursor + rel - strings.Index(cand, line)
				if s < cursor {
					s = cursor
				}
				e := s + len(cand)
				if e > len(trimmed) {
					e = len(trimmed)
				}
				return s, e
			}
		}
	}
	e := cursor + len(text)
	if e > len(trimmed) {
		e = len(trimmed)
	}
	return cursor, e
}

// firstLongLine returns the first line with at least 16 non-space runes:
// long enough to be distinctive under repeated filler text.
func firstLongLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if utf8.RuneCountInString(strings.TrimSpace(line)) >= 16 {
			return line
		}
	}
	return ""
}

// extendOverlap prepends up to OverlapChars of preceding source context to
// every non-first piece, opening at a sentence or block boundary. The
// library text itself is never rewritten — it may carry splitter-added
// context (repeated table headers) with no source span — only the overlap
// prefix comes from source. The prefix is shrunk to hold the budget.
func extendOverlap(trimmed string, parts []piece, linesAt func(start, end int) (int, int)) []piece {
	cursor := 0
	for i := range parts {
		libText := parts[i].text
		rawStart, rawEnd := locateChunk(trimmed, cursor, libText)
		start := rawStart
		if i > 0 {
			lo := rawStart - OverlapChars
			if lo < 0 {
				lo = 0
			}
			if b := boundaryAfter(trimmed, lo, rawStart, len(trimmed)); b >= 0 {
				start = b
			} else {
				start = runeBoundary(trimmed, lo)
			}
			// Shrink the prefix to hold the budget, counting the "\n"
			// joiner below.
			for start < rawStart && len(trimmed[start:rawStart])+1+len(libText) > MaxChunkChars {
				_, adv := utf8.DecodeRuneInString(trimmed[start:])
				start += adv
			}
			if pre := strings.TrimSpace(trimmed[start:rawStart]); pre != "" {
				parts[i].text = pre + "\n" + libText
			}
		}
		s, e := linesAt(start, rawEnd)
		parts[i].startLine, parts[i].endLine = s, e
		cursor = rawEnd
	}
	return parts
}

// splitSection splits a section's content into sub-chunks of at most
// MaxChunkChars characters, with up to OverlapChars overlap between adjacent
// sub-chunks. Splitting is structure-aware: fenced code blocks and markdown
// tables are atomic and never cut internally; otherwise text packs to the
// budget on paragraph, then sentence, then word boundaries. Overlap restarts
// at a sentence or block boundary rather than mid-sentence, so every chunk
// opens on clean context. Cuts never land inside a UTF-8 sequence. Line
// ranges are derived by counting newlines, anchored at the section's
// StartLine.
//
// This remains the splitter for code and plain-text source types, where
// exact byte offsets matter and markdown structure is absent. Markdown
// sections route through splitMarkdownSection instead.
func splitSection(sec Section) []piece {
	trimmed := strings.TrimSpace(sec.Content)
	// Line anchoring: leading whitespace trimmed off may contain newlines
	// the line counter must still account for.
	baseLine := sec.StartLine
	if baseLine > 0 {
		lead := sec.Content[:strings.Index(sec.Content, trimmed)]
		baseLine += strings.Count(lead, "\n")
	}
	lines := func(off, length int) (int, int) {
		if baseLine == 0 {
			return 0, 0
		}
		start := baseLine + strings.Count(trimmed[:off], "\n")
		return start, start + strings.Count(trimmed[off:off+length], "\n")
	}

	if len(trimmed) <= MaxChunkChars {
		// An unsplit chunk covers the whole section, so it inherits the
		// section's own range rather than re-deriving one from the text.
		// The two differ when a parser capped Content (a long function
		// body): the range must still span the real declaration, because
		// whole-declaration retrieval slices the stored document by it.
		return []piece{{text: trimmed, startLine: sec.StartLine, endLine: sec.EndLine}}
	}

	blocks := splitBlocks(trimmed)
	var parts []piece
	emit := func(start, end int) {
		s, e := lines(start, len(trimmed[start:end]))
		parts = append(parts, piece{text: trimmed[start:end], startLine: s, endLine: e})
	}

	// Greedy pack: accumulate whole blocks while the budget holds; an
	// oversize block falls through to the sentence/word splitter below.
	pos := 0 // start of the current open piece
	cur := 0 // end of the packed blocks so far
	flushTo := func(end int) {
		if end > pos {
			emit(pos, end)
		}
		// Overlap restarts at a sentence or block boundary at most
		// OverlapChars back, so the next piece opens on clean context.
		next := end - OverlapChars
		if next < 0 {
			next = 0
		}
		if b := boundaryAfter(trimmed, pos, next, end); b >= 0 {
			next = b
		} else {
			next = runeBoundary(trimmed, next)
		}
		if next <= pos {
			next = end // avoid infinite loop on pathological input
		}
		pos, cur = next, next
	}
	for _, b := range blocks {
		if b.end-b.start > MaxChunkChars {
			flushTo(cur)
			for _, r := range splitLongBlock(trimmed, b.start, b.end) {
				emit(r[0], r[1])
			}
			pos, cur = b.end, b.end
			continue
		}
		if cur-pos > 0 && b.end-pos > MaxChunkChars {
			flushTo(cur)
		}
		cur = b.end
	}
	flushTo(cur)
	return parts
}

// block is one structural unit of a section: a fenced code span, a table,
// or a run of prose lines. start/end are byte offsets into the trimmed
// section text. atomic units are never cut internally when they fit the
// budget; the packer only ever splits them via splitLongBlock when a
// single unit exceeds MaxChunkChars on its own.
type block struct {
	start, end int
	atomic     bool
}

// splitBlocks segments text into structural units. Fences (``` / ~~~) and
// contiguous table rows (lines starting with `|`) are atomic; prose splits
// on blank lines, and every unit boundary falls on a line break.
func splitBlocks(text string) []block {
	var out []block
	i, n := 0, len(text)
	for i < n {
		lineEnd := strings.IndexByte(text[i:], '\n')
		var line string
		var next int
		if lineEnd < 0 {
			line, next = text[i:], n
		} else {
			line, next = text[i:i+lineEnd], i+lineEnd+1
		}
		t := strings.TrimLeft(line, " \t")
		switch {
		case isFenceOpen(t):
			j := next
			for j < n {
				e := strings.IndexByte(text[j:], '\n')
				var l string
				if e < 0 {
					j = n
					break
				}
				l = text[j : j+e]
				j += e + 1
				if isFenceOpen(strings.TrimLeft(l, " \t")) {
					break
				}
			}
			// An unclosed fence runs to EOF: still one unit, still atomic
			// while it fits — a truncated sample is better whole than cut.
			out = append(out, block{i, j, true})
			i = j
		case strings.HasPrefix(t, "|"):
			j := next
			for j < n {
				e := strings.IndexByte(text[j:], '\n')
				var l string
				if e < 0 {
					j = n
					break
				}
				l = text[j : j+e]
				if !strings.HasPrefix(strings.TrimLeft(l, " \t"), "|") {
					break
				}
				j += e + 1
			}
			out = append(out, block{i, j, true})
			i = j
		case strings.TrimSpace(line) == "":
			i = next
		default:
			j := next
			for j < n {
				e := strings.IndexByte(text[j:], '\n')
				var l string
				if e < 0 {
					j = n
					break
				}
				l = text[j : j+e]
				lt := strings.TrimLeft(l, " \t")
				if strings.TrimSpace(l) == "" || isFenceOpen(lt) || strings.HasPrefix(lt, "|") {
					break
				}
				j += e + 1
			}
			out = append(out, block{i, j, false})
			i = j
		}
	}
	return out
}

// isFenceOpen reports a ``` or ~~~ fence line (open or close; the splitter
// pairs them positionally).
func isFenceOpen(t string) bool {
	return strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~")
}

// splitLongBlock cuts one oversize unit into [start,end) ranges of at most
// MaxChunkChars, preferring sentence ends, then word breaks, then a hard
// rune-safe cut. Atomicity is already lost — the unit exceeds the budget
// alone — so the goal is only clean, valid boundaries.
func splitLongBlock(text string, start, end int) [][2]int {
	var ranges [][2]int
	for start < end {
		cut := start + MaxChunkChars
		if cut >= end {
			ranges = append(ranges, [2]int{start, end})
			break
		}
		cut = runeBoundary(text, sentenceCut(text, start, cut))
		if cut <= start {
			cut = runeBoundary(text, start+MaxChunkChars)
		}
		ranges = append(ranges, [2]int{start, cut})
		start = cut
	}
	return ranges
}

// boundaryAfter finds a clean restart in text[lo:hi]: a block start
// (fence, table row, or paragraph after a blank line) or a sentence end,
// whichever comes last so overlap is maximal. -1 means no boundary found.
func boundaryAfter(text string, lo, hi, end int) int {
	if hi <= lo || hi >= end {
		return -1
	}
	best := -1
	// Block starts: beginning of a line that opens a fence, a table row,
	// or follows a blank line.
	for off := lo; off < hi; {
		e := strings.IndexByte(text[off:], '\n')
		var ls int
		if e < 0 {
			break
		}
		ls = off + e + 1
		if ls >= hi {
			break
		}
		lt := strings.TrimLeft(text[ls:untilEOL(text, ls)], " \t")
		prevBlank := false
		if ls >= 2 {
			prev := strings.TrimSpace(text[off:ls])
			prevBlank = prev == ""
		}
		if isFenceOpen(lt) || strings.HasPrefix(lt, "|") || prevBlank {
			best = ls
		}
		off = ls
	}
	if s := lastSentenceEnd(text[lo:hi]); s > 0 {
		if lo+s > best {
			best = lo + s
		}
	}
	return best
}

func untilEOL(text string, off int) int {
	if e := strings.IndexByte(text[off:], '\n'); e >= 0 {
		return off + e
	}
	return len(text)
}

// lastSentenceEnd returns the offset just past the last sentence-ending
// punctuation in s that sentenceCut would accept, or -1.
func lastSentenceEnd(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if i+1 < len(s) && unicode.IsSpace(rune(s[i+1])) {
			if s[i] == '.' || s[i] == '!' || s[i] == '?' {
				if sentenceEndOK(s, i) {
					return i + 1
				}
			}
		}
	}
	return -1
}

// sentenceCut returns the best cut point in content[start:end] by searching
// backwards from end for a sentence-ending punctuation followed by whitespace.
// Cuts that are really abbreviations, versions, or decimals are skipped:
// a dot with a digit on either side (v1.2, 3.14), a single-letter prefix
// (e.g., i.e.), or a dot inside a word (Node.js) never ends a sentence.
// If no sentence end qualifies it falls back to the last whitespace, then
// to end.
func sentenceCut(content string, start, end int) int {
	// Search backwards for ". " / "! " / "? "
	for i := end - 1; i > start; i-- {
		if i+1 < len(content) && unicode.IsSpace(rune(content[i+1])) {
			if content[i] == '.' || content[i] == '!' || content[i] == '?' {
				if sentenceEndOK(content, i) {
					return i + 1
				}
			}
		}
	}
	// Fall back to last whitespace.
	for i := end - 1; i > start; i-- {
		if unicode.IsSpace(rune(content[i])) {
			return i
		}
	}
	return end
}

// sentenceEndOK reports whether punctuation at content[i] genuinely ends a
// sentence. Dots are guilty until proven innocent: digits or letters on both
// sides mean a version, decimal, or dotted identifier, and a lone letter
// before the dot means an abbreviation.
func sentenceEndOK(content string, i int) bool {
	c := content[i]
	if c == '!' || c == '?' {
		return true
	}
	prevIsWord := func(j int) bool {
		if j < 0 || j >= len(content) {
			return false
		}
		r := rune(content[j])
		return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
	}
	prev, next := prevIsWord(i-1), prevIsWord(i+1)
	if !prev {
		return true // ". " after space/punctuation: an ellipsis tail or similar
	}
	if !next {
		// "word. " — a real end unless the word is one letter ("e. g.") or
		// the dot follows a digit ("version 2. next" is rare; "3. " at a
		// line start is a list marker, handled by keeping the boundary —
		// splitting before a list item is harmless).
		j := i - 1
		for j >= 0 && prevIsWord(j) {
			j--
		}
		word := content[j+1 : i]
		if len(word) == 1 {
			return false
		}
		if word != "" && word[len(word)-1] >= '0' && word[len(word)-1] <= '9' {
			return false
		}
		return true
	}
	// Word characters on both sides: decimal, version, dotted identifier.
	return false
}

// runeBoundary walks i back (never forward) to the nearest UTF-8 rune
// start, so byte-offset cuts cannot split a multibyte character.
func runeBoundary(s string, i int) int {
	if i <= 0 {
		return 0
	}
	if i >= len(s) {
		return len(s)
	}
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

// capRunes truncates s to at most n bytes without splitting a rune.
func capRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:runeBoundary(s, n)]
}
