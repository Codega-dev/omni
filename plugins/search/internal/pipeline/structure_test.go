package pipeline

import (
	"strings"
	"testing"
)

// A `#` inside a fenced code block is example text, not structure — web
// docs fence samples containing `## usage` constantly, and each one used
// to open a phantom section.
func TestMarkdownParser_IgnoresHeadingsInFences(t *testing.T) {
	md := "# Real\n\nbody\n\n```go\n## not a heading\nx := 1\n```\n\n## Also real\n\ntail\n"
	secs := MarkdownParser{}.Parse([]byte(md))
	var titles []string
	for _, s := range secs {
		titles = append(titles, s.Title)
	}
	joined := strings.Join(titles, "|")
	if strings.Contains(joined, "not a heading") {
		t.Fatalf("fenced heading leaked into sections: %q", joined)
	}
	if len(secs) != 2 {
		t.Fatalf("sections = %q, want [Real Also real]", joined)
	}
}

// Fenced code and tables are atomic: a long section must break around
// them, never through them.
func TestSplitSection_KeepsFencesAndTablesAtomic(t *testing.T) {
	fence := "```js\n" + strings.Repeat("const x = obj.method(arg); // v1.2\n", 10) + "```"
	table := "| a | b |\n|---|---|\n" + strings.Repeat("| 1 | 2 |\n", 10)
	filler := strings.Repeat("Filler sentence with no dots inside it at all\n", 60)
	sec := Section{Content: filler + "\n" + fence + "\n\n" + filler + "\n" + table + "\n\n" + filler}
	chunks := Chunkify([]Section{sec}, "", "markdown")
	if len(chunks) < 3 {
		t.Fatalf("chunks = %d, want the section split", len(chunks))
	}
	full := strings.Join(chunkContents(chunks), "\n---\n")
	for _, c := range chunks {
		if len(c.Content) > MaxChunkChars {
			t.Errorf("chunk over budget: %d chars", len(c.Content))
		}
	}
	// The fence and the table each survive whole inside some chunk. (The
	// library normalizes the separator row to "| --- |", so the table
	// assertion targets its rendering, not the raw source bytes.)
	if !containsChunk(chunks, "const x = obj.method(arg); // v1.2\n```") {
		t.Errorf("fence was cut mid-block:\n%s", full)
	}
	if !containsChunk(chunks, "| a | b |") || !containsChunk(chunks, "| 1 | 2 |\n| 1 | 2 |") {
		t.Errorf("table was cut mid-row or lost its header:\n%s", full)
	}
}

// Abbreviations, versions, and dotted identifiers never end a sentence:
// cutting "Node.js v1.2" or "e.g." mid-chunk orphans the continuation.
func TestSentenceCut_SkipsAbbreviations(t *testing.T) {
	cases := []struct{ text, mustStay string }{
		{"Use Node.js v1.2 for this. Then stop. " + strings.Repeat("Pad sentence here. ", 100), "Node.js v1.2"},
		{"Costs e.g. three dollars. Done now. " + strings.Repeat("Pad sentence here. ", 100), "e.g."},
		{"Pi is 3.14 exactly. Moving on. " + strings.Repeat("Pad sentence here. ", 100), "3.14"},
	}
	for _, tc := range cases {
		sec := Section{Content: tc.text}
		var kept bool
		for _, c := range Chunkify([]Section{sec}, "", "markdown") {
			if strings.Contains(c.Content, tc.mustStay) {
				kept = true
			}
		}
		if !kept {
			t.Errorf("%q was split across chunks", tc.mustStay)
		}
	}
}

// Overlap must restart on clean context: every non-first chunk opens at a
// block or sentence boundary, never mid-word.
func TestSplitSection_OverlapStartsClean(t *testing.T) {
	var sb strings.Builder
	for i := 0; sb.Len() < MaxChunkChars*3; i++ {
		sb.WriteString("Alpha beta gamma delta epsilon. \n")
	}
	chunks := Chunkify([]Section{{Content: sb.String()}}, "", "markdown")
	if len(chunks) < 3 {
		t.Fatalf("chunks = %d, want several", len(chunks))
	}
	for i := 1; i < len(chunks); i++ {
		first := strings.Fields(chunks[i].Content)
		if len(first) == 0 {
			t.Fatalf("chunk %d is empty", i)
		}
		if first[0] != "Alpha" {
			t.Errorf("chunk %d opens mid-sentence with %q", i, first[0])
		}
	}
}

func chunkContents(chunks []Chunk) []string {
	out := make([]string, len(chunks))
	for i, c := range chunks {
		out[i] = c.Content
	}
	return out
}

func containsChunk(chunks []Chunk, want string) bool {
	for _, c := range chunks {
		if strings.Contains(c.Content, want) {
			return true
		}
	}
	return false
}
