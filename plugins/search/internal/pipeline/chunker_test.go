package pipeline

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// The breadcrumb prefix belongs in the embed input only: it is retrieval
// scaffolding, not text a reader asked for. Content is what a search hit
// displays and what BM25 indexes.
func TestChunkify_ContentIsPrefixFreeEmbedInputIsNot(t *testing.T) {
	secs := []Section{{
		Level: 2, Parents: []string{"package widget"}, Title: "func Frob",
		Content: "func Frob() int { return 1 }", StartLine: 10, EndLine: 10,
		Kind: "func", Symbol: "Frob", EmbedText: "// Frob frobs.\nfunc Frob() int",
	}}
	chunks := Chunkify(secs, "code-glimmer widget.go", "")
	if len(chunks) != 1 {
		t.Fatalf("chunks = %d, want 1", len(chunks))
	}
	c := chunks[0]

	if c.Content != "func Frob() int { return 1 }" {
		t.Errorf("Content = %q, want the section text verbatim", c.Content)
	}
	for _, unwanted := range []string{"code-glimmer", "package widget >", "// Frob frobs."} {
		if strings.Contains(c.Content, unwanted) {
			t.Errorf("Content leaked embed scaffolding %q: %q", unwanted, c.Content)
		}
	}
	for _, want := range []string{
		"code-glimmer widget.go",       // context description
		"package widget > func Frob",   // breadcrumb
		"// Frob frobs.",               // EmbedText doc comment leads
		"func Frob() int { return 1 }", // then the content
	} {
		if !strings.Contains(c.EmbedInput, want) {
			t.Errorf("EmbedInput missing %q:\n%s", want, c.EmbedInput)
		}
	}
	// The dense half must precede the content so a budget truncation keeps it.
	if strings.Index(c.EmbedInput, "// Frob frobs.") > strings.Index(c.EmbedInput, "return 1") {
		t.Error("EmbedText must lead the content, not trail it")
	}
}

func TestChunkify_CarriesCodeMetadata(t *testing.T) {
	secs := []Section{{
		Level: 3, Title: "func Editor.Source", Content: "func (e *Editor) Source() string { return \"\" }",
		StartLine: 700, EndLine: 702, Kind: "method", Symbol: "Editor.Source", Receiver: "Editor",
	}}
	c := Chunkify(secs, "", "")[0]
	if c.Kind != "method" || c.Symbol != "Editor.Source" || c.Receiver != "Editor" {
		t.Errorf("metadata = %q/%q/%q", c.Kind, c.Symbol, c.Receiver)
	}
	if c.StartLine != 700 || c.EndLine != 702 {
		t.Errorf("lines = %d-%d, want 700-702", c.StartLine, c.EndLine)
	}
}

// A section with no line info must stay at 0 rather than inventing line 1 —
// consumers read 0 as "unknown".
func TestChunkify_UnknownLinesStayZero(t *testing.T) {
	c := Chunkify([]Section{{Content: "prose with no line info"}}, "", "")[0]
	if c.StartLine != 0 || c.EndLine != 0 {
		t.Errorf("lines = %d-%d, want 0-0 (unknown)", c.StartLine, c.EndLine)
	}
}

func TestSplitSection_LongSectionSplitsWithOverlapAndLineRanges(t *testing.T) {
	// Build a section of many sentences, each on its own line, well past
	// MaxChunkChars so it must split.
	var sb strings.Builder
	for i := 0; sb.Len() < MaxChunkChars*3; i++ {
		sb.WriteString("This is sentence number one and it is reasonably long. \n")
	}
	sec := Section{Content: sb.String(), StartLine: 5}
	chunks := Chunkify([]Section{sec}, "", "")

	if len(chunks) < 3 {
		t.Fatalf("chunks = %d, want the section split into several", len(chunks))
	}
	for i, c := range chunks {
		if len(c.Content) > MaxChunkChars {
			t.Errorf("chunk %d content is %d chars, over the %d cap", i, len(c.Content), MaxChunkChars)
		}
		if c.ChunkIndex != i {
			t.Errorf("chunk %d has ChunkIndex %d", i, c.ChunkIndex)
		}
		if c.StartLine < 5 {
			t.Errorf("chunk %d starts at line %d, before the section's line 5", i, c.StartLine)
		}
		if c.EndLine < c.StartLine {
			t.Errorf("chunk %d has EndLine %d before StartLine %d", i, c.EndLine, c.StartLine)
		}
	}
	// Line ranges advance with the content.
	if chunks[len(chunks)-1].StartLine <= chunks[0].StartLine {
		t.Error("later chunks must start on later lines")
	}
}

// Byte-offset slicing must never land mid-rune: a chunk that ends inside a
// UTF-8 sequence would corrupt the stored text and the embed input.
func TestSplitSection_NeverSplitsARune(t *testing.T) {
	// Multibyte throughout, no ASCII sentence boundaries or spaces to cut
	// on — forces the fallback cut paths.
	sec := Section{Content: strings.Repeat("日本語テキスト", MaxChunkChars)}
	for i, c := range Chunkify([]Section{sec}, "", "") {
		if !utf8.ValidString(c.Content) {
			t.Fatalf("chunk %d Content is not valid UTF-8", i)
		}
		if !utf8.ValidString(c.EmbedInput) {
			t.Fatalf("chunk %d EmbedInput is not valid UTF-8", i)
		}
	}
}

func TestChunkify_EmbedInputRespectsBudget(t *testing.T) {
	// A prefix plus a long EmbedText plus content would exceed the budget.
	sec := Section{
		Level: 1, Title: "T",
		Content:   strings.Repeat("x", MaxChunkChars),
		EmbedText: strings.Repeat("日", EmbedBudgetChars),
	}
	for i, c := range Chunkify([]Section{sec}, strings.Repeat("c", 200), "") {
		if len(c.EmbedInput) > EmbedBudgetChars {
			t.Errorf("chunk %d EmbedInput is %d bytes, over the %d budget",
				i, len(c.EmbedInput), EmbedBudgetChars)
		}
		if !utf8.ValidString(c.EmbedInput) {
			t.Errorf("chunk %d EmbedInput truncation split a rune", i)
		}
	}
}

// The whole point of the anchor/level fields is that a hit can name where
// it came from; Chunkify must carry them through unchanged.
func TestChunkify_SlugsHeadingsAndKeepsProvenance(t *testing.T) {
	secs := []Section{{
		Level: 2, Parents: []string{"Guide"}, Title: "The Elevation Ladder",
		Content: "body", StartLine: 3, EndLine: 4, Kind: "heading",
	}}
	c := Chunkify(secs, "", "")[0]
	if c.SectionAnchor != Slug("The Elevation Ladder") {
		t.Errorf("anchor = %q", c.SectionAnchor)
	}
	if c.SectionLevel != 2 || c.SectionTitle != "The Elevation Ladder" {
		t.Errorf("provenance = level %d title %q", c.SectionLevel, c.SectionTitle)
	}
	if len(c.SectionParents) != 1 || c.SectionParents[0] != "Guide" {
		t.Errorf("parents = %v", c.SectionParents)
	}
}

// Level-0 sections have no heading, so no breadcrumb — but the context
// description still leads the embed input.
func TestChunkify_LevelZeroHasNoBreadcrumb(t *testing.T) {
	c := Chunkify([]Section{{Content: "flat text"}}, "ctx desc", "")[0]
	if c.SectionAnchor != "" {
		t.Errorf("anchor = %q, want empty for a level-0 section", c.SectionAnchor)
	}
	if !strings.HasPrefix(c.EmbedInput, "ctx desc\n") {
		t.Errorf("EmbedInput = %q, want the context description first", c.EmbedInput)
	}
	if strings.Contains(c.EmbedInput, " > ") {
		t.Errorf("EmbedInput has a breadcrumb for a headingless section: %q", c.EmbedInput)
	}
}
