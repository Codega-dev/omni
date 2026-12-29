package pipeline

import (
	"strings"
	"testing"
)

func TestMarkdownWords(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"pictures and links": {
			"![A loaf](img/loaf(1).png \"width=20\") of [rye](https://example.com/rye?a=1) <span class=\"x\">bread</span><!-- no -->",
			"A loaf of rye  bread  ",
		},
		"a table": {
			"Before\n| Flour | Oven |\n|---|:--:|\n| Rye | 230 |\n| Spelt \\| oat | |\nAfter",
			"Before\nFlour: Rye. Oven: 230.\nFlour: Spelt | oat.\nAfter",
		},
		"bars without a header": {"| Rye | 230 |", "| Rye | 230 |"},
		"code stays": {
			"```go\na := b[c](d) // <x>\n| a |\n```\n[a](b)",
			"```go\na := b[c](d) // <x>\n| a |\n```\na",
		},
		"a diagram": {
			"```mermaid\nflowchart TD\n  A[Mix] -->|when risen| B{\"Hot?\"}\n  B -- yes --> C(Bake) --> D\n  B --> A\n  style A fill:#fff\n```\nDone",
			"Mix to Hot?: when risen.\nHot? to Bake: yes. Bake to D.\nHot? to Mix.\nDone",
		},
		"a sequence": {
			"~~~mermaid\nsequenceDiagram\n  Baker->>Oven: Is it hot?\n  Oven-->>Baker: Yes\n~~~",
			"Baker to Oven: Is it hot?\nOven to Baker: Yes.",
		},
	} {
		if got := markdownWords(c.in); got != c.want {
			t.Errorf("%s:\n%q\nwant\n%q", name, got, c.want)
		}
	}
}

// Only the embedder gets the words: what a hit shows is what was written.
func TestChunkify_MarkdownWords(t *testing.T) {
	const table = "| Flour | Oven |\n|---|---|\n| Rye | 230 |"
	sections := MarkdownParser{}.Parse([]byte("# Bread\n\n" + table))
	c := Chunkify(sections, "Baking", "markdown")
	if len(c) != 1 || c[0].Content != table || c[0].EmbedInput != "Baking\nBread\nFlour: Rye. Oven: 230." {
		t.Errorf("chunks %+v", c)
	}
	if c := Chunkify(sections, "", "text"); !strings.Contains(c[0].EmbedInput, "|---|") {
		t.Errorf("another type was read as markdown: %q", c[0].EmbedInput)
	}
}
