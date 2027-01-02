// Package pipeline transforms raw document content into indexed chunks.
// Parsers convert source bytes into []Section; the Chunker applies size
// limits and builds the embed input string each chunk carries.
//
// **invariant:** every Section produced by a Parser has Content != ""; the
// Chunker never emits a Chunk with an empty EmbedInput or an empty Content.
package pipeline

// Section is the unit a parser produces. It represents one logical block of
// content — a heading's body in markdown, a paragraph, a declaration in a
// Go file, or a length-capped slice of plain text. The Chunker consumes
// []Section independently of how they were extracted.
type Section struct {
	Level   int      // 0 = no heading; 1 = H1 … 6 = H6
	Parents []string // ancestor heading titles, outermost first
	Title   string   // empty when Level == 0
	Content string   // body text; never empty after Parse

	// StartLine/EndLine are the 1-based inclusive source lines this section
	// covers. 0 means unknown — consumers must treat 0 as "no line info",
	// never as line zero.
	StartLine int
	EndLine   int

	// Kind classifies what the section is: "package", "func", "method",
	// "type", "const", "var" for Go declarations, "heading" for prose under
	// a heading, "slide" for a slide of a deck, "" for untyped text.
	Kind string

	// Symbol is the declared name a code section defines — "Editor",
	// "Editor.Source", "MaxChunkChars". Empty for prose. Exported-ness is
	// derivable from the identifier's capitalization, so it has no field.
	Symbol string

	// Receiver is the receiver type name for methods ("Editor" for
	// func (e *Editor) Source), else empty. It is what lets a query gather
	// a type's methods across files.
	Receiver string

	// EmbedText, when non-empty, is the semantically dense head of the
	// section — for Go declarations the doc comment plus signature — that
	// the chunker leads every sub-chunk's embed input with. Empty means
	// the sub-chunk's own content is the embed input.
	EmbedText string

	// Anchor, when non-empty, is where the section is in its page in place of
	// the slug of its title. Such a section's Content is made of the source and
	// not a stretch of it, so every chunk of it covers the section's own lines.
	Anchor string
}

// Parser converts raw document bytes into a flat list of sections.
// The source_type field on an index request selects the parser.
type Parser interface {
	Parse(content []byte) []Section
}

// registry maps source_type strings to parsers. Unknown types fall through to
// the length parser via Lookup.
var registry = map[string]Parser{
	"markdown":  &MarkdownParser{},
	"paragraph": &ParagraphParser{},
	"length":    &LengthParser{},
	"go":        &GoParser{},
	"slides":    &SlidesParser{},
}

// Lookup returns the parser for the given source type, defaulting to the
// length parser for unrecognised types.
func Lookup(sourceType string) Parser {
	if p, ok := registry[sourceType]; ok {
		return p
	}
	return &LengthParser{}
}
