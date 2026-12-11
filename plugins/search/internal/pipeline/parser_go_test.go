package pipeline

import (
	"fmt"
	"strings"
	"testing"
)

const goParserFullSrc = `// Package widget assembles widgets.
//
// **invariant:** something
package widget

// Frob frobs the widget.
//
// **invariant:** something
func Frob() int { return 1 }

// Thing is a thing.
//
// **invariant:** something
type Thing struct{ n int }

// Name reports the thing's name.
func (t *Thing) Name() string { return "thing" }

// Limits for things.
const (
	MaxThings = 8
	minThings = 1
)

var Registry = map[string]int{}

func helper() {}

type widgetState struct{}
`

func TestGoParser(t *testing.T) {
	cases := []struct {
		name  string
		src   string
		check func(t *testing.T, secs []Section)
	}{
		{
			name: "exported decls with package comment",
			src:  goParserFullSrc,
			check: func(t *testing.T, secs []Section) {
				pkg := findSection(t, secs, "package widget")
				if pkg.Level != 1 {
					t.Errorf("package section level = %d, want 1", pkg.Level)
				}
				if len(pkg.Parents) != 0 {
					t.Errorf("package section parents = %v, want none", pkg.Parents)
				}
				if !strings.Contains(pkg.Content, "**invariant:** something") {
					t.Errorf("package doc invariant line missing from %q", pkg.Content)
				}

				// Package-level declarations sit at Level 2 under the package.
				for _, tc := range []struct {
					title    string
					fragment string
					kind     string
					symbol   string
				}{
					{"func Frob", "**invariant:** something", "func", "Frob"},
					{"func Frob", "func Frob() int { return 1 }", "func", "Frob"},
					{"type Thing", "**invariant:** something", "type", "Thing"},
					{"type Thing", "type Thing struct{ n int }", "type", "Thing"},
					{"const MaxThings …", "// Limits for things.", "const", "MaxThings"},
					{"const MaxThings …", "minThings = 1", "const", "MaxThings"},
					{"var Registry", "map[string]int{}", "var", "Registry"},
					// Unexported declarations are indexed too — an unexported
					// helper is exactly what a "how does this work" question
					// needs to reach.
					{"func helper", "func helper() {}", "func", "helper"},
					{"type widgetState", "type widgetState struct{}", "type", "widgetState"},
				} {
					sec := findSection(t, secs, tc.title)
					if sec.Level != 2 {
						t.Errorf("%q level = %d, want 2", tc.title, sec.Level)
					}
					if len(sec.Parents) != 1 || sec.Parents[0] != "package widget" {
						t.Errorf("%q parents = %v, want [package widget]", tc.title, sec.Parents)
					}
					if !strings.Contains(sec.Content, tc.fragment) {
						t.Errorf("%q content missing %q:\n%s", tc.title, tc.fragment, sec.Content)
					}
					if sec.Kind != tc.kind || sec.Symbol != tc.symbol {
						t.Errorf("%q kind/symbol = %q/%q, want %q/%q",
							tc.title, sec.Kind, sec.Symbol, tc.kind, tc.symbol)
					}
					if sec.Receiver != "" {
						t.Errorf("%q receiver = %q, want empty", tc.title, sec.Receiver)
					}
				}

				// A method nests under the type it is declared with, so a
				// query for the type reaches its methods.
				m := findSection(t, secs, "func Thing.Name")
				if m.Level != 3 {
					t.Errorf("method level = %d, want 3 (nested under its type)", m.Level)
				}
				want := []string{"package widget", "type Thing"}
				if len(m.Parents) != 2 || m.Parents[0] != want[0] || m.Parents[1] != want[1] {
					t.Errorf("method parents = %v, want %v", m.Parents, want)
				}
				if m.Kind != "method" || m.Symbol != "Thing.Name" || m.Receiver != "Thing" {
					t.Errorf("method kind/symbol/receiver = %q/%q/%q, want method/Thing.Name/Thing",
						m.Kind, m.Symbol, m.Receiver)
				}
				if !strings.Contains(m.Content, "// Name reports the thing's name.") {
					t.Errorf("method doc comment missing:\n%s", m.Content)
				}
				// The method is ordered directly after its type.
				typeIdx, methodIdx := sectionIndex(secs, "type Thing"), sectionIndex(secs, "func Thing.Name")
				if methodIdx != typeIdx+1 {
					t.Errorf("method at %d, want directly after its type at %d", methodIdx, typeIdx)
				}

				// EmbedText leads with the dense half: doc comment + signature,
				// no body.
				if !strings.Contains(m.EmbedText, "func (t *Thing) Name() string") {
					t.Errorf("method EmbedText missing signature: %q", m.EmbedText)
				}
				if strings.Contains(m.EmbedText, `return "thing"`) {
					t.Errorf("method EmbedText should omit the body: %q", m.EmbedText)
				}
			},
		},
		{
			name: "line numbers point at the declaration",
			src:  goParserFullSrc,
			check: func(t *testing.T, secs []Section) {
				lines := strings.Split(goParserFullSrc, "\n")
				for _, sec := range secs {
					if sec.StartLine <= 0 || sec.EndLine < sec.StartLine {
						t.Errorf("%q lines = %d-%d, want a valid 1-based range",
							sec.Title, sec.StartLine, sec.EndLine)
						continue
					}
					if sec.EndLine > len(lines) {
						t.Errorf("%q EndLine %d past EOF (%d lines)", sec.Title, sec.EndLine, len(lines))
					}
				}
				// Spot-check one: "type Thing" opens on its doc comment.
				ty := findSection(t, secs, "type Thing")
				if got := lines[ty.StartLine-1]; !strings.Contains(got, "// Thing is a thing.") {
					t.Errorf("type Thing StartLine %d is %q, want its doc comment", ty.StartLine, got)
				}
				if got := lines[ty.EndLine-1]; !strings.Contains(got, "type Thing struct") {
					t.Errorf("type Thing EndLine %d is %q, want the declaration", ty.EndLine, got)
				}
			},
		},
		{
			name: "method whose receiver type is in another file",
			src: `package widget

// Render draws it.
func (o *Offsite) Render() {}
`,
			check: func(t *testing.T, secs []Section) {
				sec := findSection(t, secs, "func Offsite.Render")
				// No local type to nest under, but the receiver is still
				// recorded — that is what makes cross-file method gathering
				// a metadata query rather than a parse.
				if sec.Receiver != "Offsite" || sec.Symbol != "Offsite.Render" {
					t.Errorf("receiver/symbol = %q/%q, want Offsite/Offsite.Render",
						sec.Receiver, sec.Symbol)
				}
				if len(sec.Parents) != 2 || sec.Parents[1] != "type Offsite" {
					t.Errorf("parents = %v, want the absent type named", sec.Parents)
				}
			},
		},
		{
			name: "unparseable input falls back",
			src:  "func {{{ this is not go",
			check: func(t *testing.T, secs []Section) {
				if len(secs) != 1 {
					t.Fatalf("got %d sections, want 1", len(secs))
				}
				if secs[0].Level != 0 || secs[0].Title != "" {
					t.Errorf("fallback section = %+v, want flat level-0", secs[0])
				}
				if secs[0].Content != "func {{{ this is not go" {
					t.Errorf("fallback content = %q", secs[0].Content)
				}
			},
		},
		{
			name: "a file with no exported surface is fully indexed",
			src: `// Package internalonly has no public surface.
package internalonly

func helper() {}

type widget struct{}

const answer = 42
`,
			check: func(t *testing.T, secs []Section) {
				// Previously this collapsed to one section listing bare
				// identifier names. Each declaration now carries its own
				// source, so an unexported-only file is as searchable as
				// any other.
				pkg := findSection(t, secs, "package internalonly")
				if pkg.Level != 1 || !strings.Contains(pkg.Content, "no public surface") {
					t.Errorf("package section = %+v", pkg)
				}
				for _, tc := range []struct{ title, fragment string }{
					{"func helper", "func helper() {}"},
					{"type widget", "type widget struct{}"},
					{"const answer", "const answer = 42"},
				} {
					sec := findSection(t, secs, tc.title)
					if !strings.Contains(sec.Content, tc.fragment) {
						t.Errorf("%q content = %q, want to contain %q", tc.title, sec.Content, tc.fragment)
					}
				}
			},
		},
		{
			name: "oversized function body truncated",
			src:  oversizedFuncSrc(),
			check: func(t *testing.T, secs []Section) {
				sec := findSection(t, secs, "func Big")
				if !strings.HasSuffix(sec.Content, "\n…") {
					t.Fatalf("content does not end with line-boundary ellipsis: %q",
						sec.Content[len(sec.Content)-40:])
				}
				if len(sec.Content) > goDeclMaxBytes+len("\n…") {
					t.Errorf("content length %d exceeds cap %d", len(sec.Content), goDeclMaxBytes)
				}
				lines := strings.Split(strings.TrimSuffix(sec.Content, "\n…"), "\n")
				last := lines[len(lines)-1]
				if !strings.HasSuffix(last, "// filler") {
					t.Errorf("truncation split a line; last line = %q", last)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			secs := Lookup("go").Parse([]byte(tc.src))
			if len(secs) == 0 {
				t.Fatal("Parse returned zero sections for non-empty input")
			}
			for _, sec := range secs {
				if sec.Content == "" {
					t.Errorf("section %q has empty Content", sec.Title)
				}
			}
			tc.check(t, secs)
		})
	}
}

// oversizedFuncSrc builds a valid file whose one exported function is well
// past goDeclMaxBytes, with every body line ending in a known marker so the
// test can verify truncation happened on a line boundary.
func oversizedFuncSrc() string {
	var sb strings.Builder
	sb.WriteString("package big\n\n// Big does a lot.\nfunc Big() {\n")
	for i := 0; sb.Len() < goDeclMaxBytes*3; i++ {
		fmt.Fprintf(&sb, "\tprintln(%d) // filler\n", i)
	}
	sb.WriteString("}\n")
	return sb.String()
}

// sectionIndex returns the position of the section with the given title,
// or -1. Order matters for the receiver-grouped tree.
func sectionIndex(secs []Section, title string) int {
	for i, s := range secs {
		if s.Title == title {
			return i
		}
	}
	return -1
}

// findSection fails the test if no section has the given title.
func findSection(t *testing.T, secs []Section, title string) Section {
	t.Helper()
	for _, s := range secs {
		if s.Title == title {
			return s
		}
	}
	var titles []string
	for _, s := range secs {
		titles = append(titles, s.Title)
	}
	t.Fatalf("no section titled %q; have %v", title, titles)
	return Section{}
}
