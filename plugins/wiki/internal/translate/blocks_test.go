package translate

import (
	"strings"
	"testing"
)

// sampleBody holds every kind of block the splitter knows.
const sampleBody = `# Berth Handling

Tie the boat to the cleat. See [the guide](/guide) for details.

## Steps

1. Open the gate.
2. Moor the boat.
   Keep it straight.
3. Close the gate.

| Tide | Time | Notes |
| --- | --- | --- |
| High | 5 pm | usual |
| Low | 8 pm | rare |

> Do not force the gate.
> It will bend.

` + "```" + `bash
echo "not translated"
` + "```" + `

Setext Heading
==============

    indented code here

- alpha
- beta

<div class="note">raw html</div>

---

Final paragraph.

[image1]: <data:image/png;base64,AAAA>
[image2]: /images/two.png
`

func TestSplitBlocks_IsLossless(t *testing.T) {
	bodies := []string{
		sampleBody,
		"",
		"\n\n",
		"One paragraph, no trailing newline",
		"\n\nleading blanks\n\ntwo\n",
		"```\nunclosed fence\n\nstill inside\n",
		"# Only a heading\n",
	}
	for _, body := range bodies {
		lead, blocks := SplitBlocks(body)
		if got := JoinBlocks(lead, blocks); got != body {
			t.Errorf("round trip changed the document:\n got %q\nwant %q", got, body)
		}
	}
}

func TestSplitBlocks_ClassifiesEachKind(t *testing.T) {
	_, blocks := SplitBlocks(sampleBody)
	want := []BlockKind{
		BlockHeading,      // # Berth Handling
		BlockParagraph,    // Tie the boat...
		BlockHeading,      // ## Steps
		BlockList,         // ordered list
		BlockTable,        // tide table
		BlockQuote,        // do not force
		BlockCodeFence,    // bash fence
		BlockHeading,      // setext
		BlockIndentedCode, // indented code
		BlockList,         // bullets
		BlockHTML,         // div
		BlockThematic,     // ---
		BlockParagraph,    // final paragraph
		BlockRefDefs,      // both definitions, grouped
	}
	if len(blocks) != len(want) {
		var got []string
		for _, b := range blocks {
			got = append(got, string(b.Kind)+":"+strings.SplitN(b.Text, "\n", 2)[0])
		}
		t.Fatalf("expected %d blocks, got %d:\n%s", len(want), len(blocks), strings.Join(got, "\n"))
	}
	for i, kind := range want {
		if blocks[i].Kind != kind {
			t.Errorf("block %d: kind = %q, want %q (text %q)", i, blocks[i].Kind, kind, blocks[i].Text)
		}
	}
}

func TestSplitBlocks_KeepsFenceContentsWhole(t *testing.T) {
	body := "Intro.\n\n```go\nfunc main() {\n\n\tprintln(\"hi\")\n}\n```\n\nOutro.\n"
	_, blocks := SplitBlocks(body)
	if len(blocks) != 3 {
		t.Fatalf("expected 3 blocks, got %d", len(blocks))
	}
	if blocks[1].Kind != BlockCodeFence {
		t.Fatalf("block 1 kind = %q", blocks[1].Kind)
	}
	if !strings.Contains(blocks[1].Text, "\n\n\tprintln") {
		t.Errorf("blank line inside the fence was lost: %q", blocks[1].Text)
	}
}

func TestSplitBlocks_LooseListStaysOneBlock(t *testing.T) {
	body := "- first item\n\n- second item\n\n- third item\n\nA following paragraph.\n"
	_, blocks := SplitBlocks(body)
	if len(blocks) != 2 {
		t.Fatalf("expected list + paragraph, got %d blocks: %#v", len(blocks), blocks)
	}
	if blocks[0].Kind != BlockList || signatureOf(blocks[0]).Items != 3 {
		t.Errorf("loose list was split: %q", blocks[0].Text)
	}
}

func TestSplitBlocks_ReportsLineNumbers(t *testing.T) {
	body := "# One\n\nTwo.\n\nThree.\n"
	_, blocks := SplitBlocks(body)
	wantLines := []int{1, 3, 5}
	for i, want := range wantLines {
		if blocks[i].Line != want {
			t.Errorf("block %d line = %d, want %d", i, blocks[i].Line, want)
		}
	}
}

func TestSignatureOf_IgnoresProse(t *testing.T) {
	en := "| Tide | Time |\n| --- | --- |\n| High | 5 pm |\n"
	es := "| Marea | Hora |\n| --- | --- |\n| Alta | 5 pm |\n"
	_, enBlocks := SplitBlocks(en)
	_, esBlocks := SplitBlocks(es)
	if diff := signatureOf(enBlocks[0]).diff(signatureOf(esBlocks[0])); diff != nil {
		t.Errorf("a faithful table translation should have no structural diff, got %v", diff)
	}
}

func TestSignatureOf_CatchesStructuralDamage(t *testing.T) {
	cases := []struct {
		name, source, translated, wantSubstring string
	}{
		{"heading level", "## Reports\n", "# Informes\n", "heading level"},
		{"table column dropped", "| A | B |\n| --- | --- |\n| 1 | 2 |\n", "| A |\n| --- |\n| 1 |\n", "table columns"},
		{"table row dropped", "| A | B |\n| --- | --- |\n| 1 | 2 |\n| 3 | 4 |\n", "| A | B |\n| --- | --- |\n| 1 | 2 |\n", "item count"},
		{"list item dropped", "- one\n- two\n- three\n", "- uno\n- dos\n", "item count"},
		{"list became ordered", "- one\n- two\n", "1. uno\n2. dos\n", "marker"},
		{"link dropped", "See [here](/x) and [there](/y).\n", "Vea [aquí](/x).\n", "link count"},
		{"protected span dropped", "Run {{NT:0}} then {{NT:1}}.\n", "Ejecute {{NT:0}}.\n", "number of kept spans"},
		{"paragraph became a list", "One thing then another.\n", "- una cosa\n- otra\n", "block kind"},
		{"quote nesting lost", "> > deep\n", "> plano\n", "quote nesting"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, src := SplitBlocks(tc.source)
			_, trans := SplitBlocks(tc.translated)
			diff := signatureOf(src[0]).diff(signatureOf(trans[0]))
			if len(diff) == 0 {
				t.Fatalf("expected a structural diff for %s", tc.name)
			}
			if !strings.Contains(strings.Join(diff, "; "), tc.wantSubstring) {
				t.Errorf("diff %v does not mention %q", diff, tc.wantSubstring)
			}
		})
	}
}

// hostileDocuments are legal markdown that is awkward to split.
var hostileDocuments = map[string]string{
	"empty":                      "",
	"only blank lines":           "\n\n\n",
	"no trailing newline":        "A paragraph with no newline at the end",
	"crlf":                       "---\r\ntitle: X\r\n---\r\n\r\n# Heading\r\n\r\nBody.\r\n",
	"tabs for indentation":       "- item\n\tcontinued under it\n\nAfter.\n",
	"fence holding delimiters":   "Intro.\n\n```\n---\ntitle: not front matter\n---\n```\n\nAfter.\n",
	"fence holding list markers": "```\n- not a list\n1. not ordered\n> not a quote\n```\n",
	"unterminated fence":         "Before.\n\n```go\nfunc F() {\n",
	"fence inside a list":        "1. Step one:\n\n   ```sh\n   run --it\n   ```\n\n2. Step two.\n",
	"table inside a list":        "- intro:\n\n  | A | B |\n  | --- | --- |\n  | 1 | 2 |\n\n- after\n",
	"nested quotes":              "> outer\n> > inner\n> > > deepest\n\nAfter.\n",
	"setext headings":            "Title\n=====\n\nSubtitle\n--------\n\nBody.\n",
	"thematic break run":         "A.\n\n---\n\nB.\n\n***\n\nC.\n\n___\n\nD.\n",
	"indented code":              "Intro.\n\n    indented code\n    more code\n\nAfter.\n",
	"html block":                 "<div class=\"note\">\n  <p>text</p>\n</div>\n\nAfter.\n",
	"reference definitions":      "Text[a] and[b].\n\n[a]: /one\n[b]: /two\n",
	"consecutive headings":       "# One\n## Two\n### Three\n",
	"list without blank lines":   "Intro.\n- a\n- b\nAfter.\n",
	"unicode and emoji":          "# Título 🧪\n\nTexto con acentos: áéíóú, 中文, العربية.\n",
	"very long line":             "# H\n\n" + strings.Repeat("word ", 5000) + "\n",
	"trailing whitespace":        "A paragraph.   \n\nAnother.\t\n",
	"mask placeholders":          "Run {{NT:0}} then {{NT:1}}.\n\n{{NT:2}}\n",
	"front matter only":          "---\ntitle: X\n---\n",
	"empty front matter":         "---\n---\n\nBody.\n",
	"broken front matter":        "---\ntitle: [unclosed\n---\n\nBody.\n",
}

// Diffing, splicing and checking all assume that a document can be taken apart and
// put back byte for byte.
func TestExploratory_SplittingIsLosslessOnHostileDocuments(t *testing.T) {
	for name, doc := range hostileDocuments {
		t.Run(name, func(t *testing.T) {
			fm, body := SplitMatter(doc)
			if fm+body != doc {
				t.Fatalf("front matter split lost bytes:\n fm=%q\n body=%q", fm, body)
			}
			lead, blocks := SplitBlocks(body)
			if got := JoinBlocks(lead, blocks); got != body {
				t.Fatalf("block split lost bytes:\n got %q\nwant %q", got, body)
			}
			for i, b := range blocks {
				if b.Text == "" {
					t.Errorf("block %d is empty, which no block should be", i)
				}
				if strings.TrimSpace(b.Text) == "" {
					t.Errorf("block %d is only whitespace: %q", i, b.Text)
				}
			}
		})
	}
}
