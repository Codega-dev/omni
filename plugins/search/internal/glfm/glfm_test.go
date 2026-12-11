package glfm

import (
	"strings"
	"testing"
)

func TestSources_OrderedRankListWithCitations(t *testing.T) {
	got := Sources([]Source{
		{Title: "func Editor.Source", Path: "glimmer/editors/editor.go",
			URL: "https://x/editor.go#l702", StartLine: 702, EndLine: 718},
		{Title: "The elevation ladder", Path: "docs/kb/elevation.md",
			URL: "https://x/elevation.md#the-elevation-ladder"},
	})

	want := "## Sources\n\n" +
		"1. [glimmer/editors/editor.go § func Editor.Source](https://x/editor.go#l702)" +
		" — `glimmer/editors/editor.go#L702-L718`\n" +
		"2. [docs/kb/elevation.md § The elevation ladder](https://x/elevation.md#the-elevation-ladder)\n"
	if got != want {
		t.Errorf("Sources()\n got: %q\nwant: %q", got, want)
	}
}

// A raw score must never reach the reader: its meaning changes with the
// search mode, so a number here would read as a relevance percentage it is
// not. Rank is the only signal.
func TestSources_CarriesNoScore(t *testing.T) {
	got := Sources([]Source{{Title: "T", Path: "p.go", URL: "https://x"}})
	for _, bad := range []string{"0.", "%", "score", "Score"} {
		if strings.Contains(got, bad) {
			t.Errorf("sources section leaked a score-like token %q:\n%s", bad, got)
		}
	}
}

func TestSources_EmptyRendersNothing(t *testing.T) {
	if got := Sources(nil); got != "" {
		t.Errorf("Sources(nil) = %q, want empty so callers can concatenate", got)
	}
}

func TestSources_DegradesWithoutURLOrTitle(t *testing.T) {
	got := Sources([]Source{
		{Title: "Only a title"},
		{Path: "only/a/path.go"},
		{},
	})
	for _, want := range []string{"1. Only a title", "2. only/a/path.go", "3. (untitled)"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "]()") {
		t.Errorf("emitted an empty link target:\n%s", got)
	}
}

func TestCitation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		path       string
		start, end int
		want       string
	}{
		{"range", "a/b.go", 10, 20, "`a/b.go#L10-L20`"},
		// A single line repeats itself so anything parsing citations back
		// sees one uniform shape.
		{"single line", "a/b.go", 42, 42, "`a/b.go#L42-L42`"},
		{"end before start is clamped", "a/b.go", 42, 0, "`a/b.go#L42-L42`"},
		// 0 means unknown, never line zero.
		{"unknown lines cite the bare path", "a/b.go", 0, 0, "`a/b.go`"},
		{"no path cites nothing", "", 1, 2, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Citation(tc.path, tc.start, tc.end); got != tc.want {
				t.Errorf("Citation(%q,%d,%d) = %q, want %q", tc.path, tc.start, tc.end, got, tc.want)
			}
		})
	}
}

// A backtick inside inline code would end the span early, and the writer's
// multi-backtick delimiter form is not stable across round trips.
func TestCitation_BacktickPathIsNotWrappedInCode(t *testing.T) {
	got := Citation("weird/`name`.go", 1, 2)
	if strings.HasPrefix(got, "`") {
		t.Errorf("wrapped a backtick-bearing path in inline code: %q", got)
	}
}

func TestComposeSummary(t *testing.T) {
	srcs := []Source{{Title: "T", Path: "p.go", URL: "https://x"}}

	full := ComposeSummary("The answer.", srcs)
	if !strings.HasPrefix(full, "The answer.\n\n## Sources\n") {
		t.Errorf("summary and sources not separated by one blank line:\n%q", full)
	}
	if got := ComposeSummary("The answer.", nil); got != "The answer." {
		t.Errorf("no sources should yield the bare summary, got %q", got)
	}
	if got := ComposeSummary("", srcs); !strings.HasPrefix(got, "## Sources") {
		t.Errorf("no summary should yield the bare sources section, got %q", got)
	}
	if got := ComposeSummary("  \n ", nil); got != "" {
		t.Errorf("empty both ways = %q, want empty", got)
	}
}

func TestDeclBlock_FencedCodeThenCitation(t *testing.T) {
	got := DeclBlock("go", "func Source() string {\n\treturn \"\"\n}", "e/editor.go", 702, 718)
	want := "```go\nfunc Source() string {\n\treturn \"\"\n}\n```\n\n`e/editor.go#L702-L718`\n"
	if got != want {
		t.Errorf("DeclBlock()\n got: %q\nwant: %q", got, want)
	}
}

// GLFM has no nested fences: content carrying a fence line would close the
// block early, so it must not be emitted fenced. A Go raw string literal
// holding a markdown sample is the realistic way this arises — a fence
// inside a // comment is harmless, since a closing fence line may hold
// nothing but backticks.
func TestDeclBlock_ContentWithAFenceUsesIndentedBlock(t *testing.T) {
	content := "var sample = `\n```go\nx := 1\n```\n`"
	got := DeclBlock("go", content, "a.go", 1, 6)

	if strings.HasPrefix(got, "```") {
		t.Fatalf("fenced a body that itself contains a fence:\n%s", got)
	}
	// Split off the citation; every remaining line must carry the indent
	// that makes it a code block (TrimSpace here would eat the very indent
	// under test).
	block := strings.SplitN(got, "\n\n`", 2)[0]
	for _, line := range strings.Split(block, "\n") {
		if !strings.HasPrefix(line, "    ") {
			t.Errorf("indented block line lacks its indent: %q", line)
		}
	}
	if !strings.Contains(got, "`a.go#L1-L6`") {
		t.Errorf("citation missing:\n%s", got)
	}
}

func TestDeclBlock_NoLangEmitsBareFence(t *testing.T) {
	got := DeclBlock("", "plain", "a.txt", 0, 0)
	if !strings.HasPrefix(got, "```\nplain\n```") {
		t.Errorf("got %q, want a bare fence", got)
	}
	if !strings.Contains(got, "`a.txt`") {
		t.Errorf("unknown lines should still cite the path: %q", got)
	}
}

// A fence inside a line comment cannot close the block (a closing fence
// line may contain nothing but backticks), so it must not force the
// indented fallback — fenced output is the more readable form.
func TestDeclBlock_FenceInsideACommentStaysFenced(t *testing.T) {
	content := "// Example:\n//\n//\t```go\n//\tx := 1\n//\t```\nfunc F() {}"
	got := DeclBlock("go", content, "a.go", 1, 6)
	if !strings.HasPrefix(got, "```go\n") {
		t.Errorf("fell back to an indented block unnecessarily:\n%s", got)
	}
}
