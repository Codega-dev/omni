package main

import (
	"strings"
	"testing"
)

const symbolTestSrc = `// Package editors edits documents.
package editors

// Editor is a document editor.
//
// **invariant:** Doc is never nil.
type Editor struct {
	// Path is where the document came from.
	Path string
	// Doc is the parsed tree.
	Doc  Node
	dirty bool
}

// Source serializes the document back to text.
func (e *Editor) Source() string { return "" }

func (e *Editor) internalHelper() {}

// NewEditor builds an empty editor.
func NewEditor(id string) *Editor { return &Editor{} }

func unexportedFunc() {}
`

func TestParseFileAround_FieldsAndSiblingFunctions(t *testing.T) {
	fields, funcs := parseFileAround(symbolTestSrc, "Editor", "e/editor.go", false)

	if len(fields) != 2 {
		t.Fatalf("fields = %+v, want the two exported ones", fields)
	}
	if fields[0].Name != "Path" || fields[0].Type != "string" {
		t.Errorf("field 0 = %+v", fields[0])
	}
	if !strings.Contains(fields[0].Doc, "where the document came from") {
		t.Errorf("field doc missing: %q", fields[0].Doc)
	}
	if fields[1].Name != "Doc" || fields[1].Type != "Node" {
		t.Errorf("field 1 = %+v", fields[1])
	}

	// Methods come from the index (they can live in other files), so the
	// AST pass returns only plain functions.
	if len(funcs) != 1 || funcs[0].Name != "NewEditor" {
		t.Fatalf("funcs = %+v, want only NewEditor", funcs)
	}
	if !strings.Contains(funcs[0].Signature, "func NewEditor(id string) *Editor") {
		t.Errorf("signature = %q", funcs[0].Signature)
	}
	if strings.Contains(funcs[0].Signature, "return") {
		t.Errorf("signature includes the body: %q", funcs[0].Signature)
	}
	if funcs[0].StartLine <= 0 || funcs[0].EndLine < funcs[0].StartLine {
		t.Errorf("func lines = %d-%d", funcs[0].StartLine, funcs[0].EndLine)
	}
}

func TestParseFileAround_IncludeUnexported(t *testing.T) {
	fields, funcs := parseFileAround(symbolTestSrc, "Editor", "e/editor.go", true)

	var names []string
	for _, f := range fields {
		names = append(names, f.Name)
	}
	if len(fields) != 3 || names[2] != "dirty" {
		t.Errorf("fields = %v, want the unexported one included", names)
	}
	found := false
	for _, f := range funcs {
		if f.Name == "unexportedFunc" {
			found = true
		}
	}
	if !found {
		t.Errorf("funcs = %+v, want unexportedFunc included", funcs)
	}
}

// A struct view without fields still beats an error, so unparseable input
// degrades to nothing rather than failing the request.
func TestParseFileAround_UnparseableDegrades(t *testing.T) {
	fields, funcs := parseFileAround("this is not go {{{", "Editor", "x.go", false)
	if fields != nil || funcs != nil {
		t.Errorf("want nothing from unparseable input, got %+v / %+v", fields, funcs)
	}
}

func TestSplitDocAndDecl(t *testing.T) {
	doc, decl := splitDocAndDecl("// Source serializes.\n// Second line.\nfunc (e *Editor) Source() string { return \"\" }")
	if doc != "// Source serializes.\n// Second line." {
		t.Errorf("doc = %q", doc)
	}
	if decl != `func (e *Editor) Source() string { return "" }` {
		t.Errorf("decl = %q", decl)
	}

	// No doc comment at all.
	doc, decl = splitDocAndDecl("func F() {}")
	if doc != "" || decl != "func F() {}" {
		t.Errorf("undocumented decl split wrong: %q / %q", doc, decl)
	}
}

func TestFirstSentence(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"// Source serializes the document back to text.", "Source serializes the document back to text."},
		{"// One. Two.", "One."},
		{"// No period here", "No period here"},
		{"// First line.\n//\n// A later paragraph.", "First line."},
		{"", ""},
	} {
		if got := firstSentence(tc.in); got != tc.want {
			t.Errorf("firstSentence(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// A signature broken across lines would end an inline-code span early, so
// list rendering must collapse it.
func TestOneLine(t *testing.T) {
	got := oneLine("func F(\n\ta int,\n\tb string,\n) error")
	if strings.Contains(got, "\n") {
		t.Errorf("oneLine left a newline: %q", got)
	}
	if got != "func F( a int, b string, ) error" {
		t.Errorf("oneLine = %q", got)
	}
}

func TestPackageOf(t *testing.T) {
	if got := packageOf([]string{"package editors", "type Editor"}); got != "editors" {
		t.Errorf("packageOf = %q, want editors", got)
	}
	if got := packageOf(nil); got != "" {
		t.Errorf("packageOf(nil) = %q, want empty", got)
	}
}

func TestRenderSymbolGLFM_CardShape(t *testing.T) {
	m := symbolMatch{
		RepoID: "code-glimmer", Path: "e/editor.go", Symbol: "Editor", Kind: "type",
		Doc: "// Editor is a document editor.", Decl: "type Editor struct{ Path string }",
		StartLine: 10, EndLine: 14,
		Fields:        []symbolField{{Name: "Path", Type: "string", Doc: "// Where it came from.", Exported: true}},
		Methods:       []symbolFunc{{Name: "Source", Receiver: "Editor", Signature: "func (e *Editor) Source() string", Doc: "// Serializes it.", Path: "e/editor.go", StartLine: 20, EndLine: 22}},
		FuncsSameFile: []symbolFunc{{Name: "NewEditor", Signature: "func NewEditor() *Editor", Path: "e/editor.go", StartLine: 30, EndLine: 31}},
	}
	got := renderSymbolGLFM(m)

	for _, want := range []string{
		"### type Editor",
		"```go\ntype Editor struct{ Path string }\n```",
		"`e/editor.go#L10-L14`",
		"**Fields**",
		"- `Path string` — Where it came from.",
		"**Methods**",
		"- `func (e *Editor) Source() string` — Serializes it. `e/editor.go#L20-L22`",
		"**Functions in the same file**",
		"- `func NewEditor() *Editor` `e/editor.go#L30-L31`",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("card missing %q:\n%s", want, got)
		}
	}
}

// Empty sections must not render as bare headings with nothing under them.
func TestRenderSymbolGLFM_OmitsEmptySections(t *testing.T) {
	got := renderSymbolGLFM(symbolMatch{Symbol: "F", Kind: "func", Decl: "func F()", Path: "a.go", StartLine: 1, EndLine: 1})
	for _, unwanted := range []string{"**Fields**", "**Methods**", "**Functions in the same file**"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("rendered an empty section %q:\n%s", unwanted, got)
		}
	}
}
