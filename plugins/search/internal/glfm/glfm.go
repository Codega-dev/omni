// Package glfm renders search output as GLFM — the document text format
// every surface in this project reads and writes, specified normatively in
// the glimmer knowledge base at docs/kb/glfm.md.
//
// This package is the single producer of those shapes. Consumers (the
// garnish chat, the mci tools) display what it returns verbatim rather
// than re-rendering from the structured JSON alongside it: two formatters
// drift, one does not.
//
// **invariant:** every string returned here is valid GLFM that survives
// the editor round trip — no emphasis spans a line break, no fence is
// nested inside another, and inline code never wraps text containing
// backticks.
package glfm

import (
	"fmt"
	"strings"
)

// Source is one retrieved chunk, reduced to what a citation needs.
type Source struct {
	Title string // section title, e.g. "func Editor.Source"
	Path  string // repo-relative path, e.g. "glimmer/editors/editor.go"
	URL   string // absolute link; empty renders the entry unlinked
	// StartLine/EndLine are 1-based inclusive; 0 means unknown and
	// suppresses the line fragment rather than citing line zero.
	StartLine int
	EndLine   int
}

// Sources renders the sources section: a level-2 heading followed by an
// ordered list in rank order.
//
// The list carries no relevance score. A score's meaning changes with the
// search mode — reciprocal-rank fusion in hybrid, cosine in semantic, a
// constant in filename — so rendering one as though it were a percentage
// would mislead. Rank is the only ranking signal a reader gets.
//
// Returns "" for no sources, so callers can concatenate unconditionally.
func Sources(sources []Source) string {
	if len(sources) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.WriteString("## Sources\n\n")
	for i, s := range sources {
		fmt.Fprintf(&sb, "%d. %s", i+1, link(s.label(), s.URL))
		if cite := Citation(s.Path, s.StartLine, s.EndLine); cite != "" && s.hasLines() {
			// The path is already in the label; add the line range only,
			// which is what makes the entry actionable for code.
			fmt.Fprintf(&sb, " — %s", cite)
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// label is the human-readable name of a source: "path § section", or just
// the path when the chunk is the whole document.
func (s Source) label() string {
	switch {
	case s.Path == "":
		return orPlaceholder(s.Title)
	case s.Title == "":
		return s.Path
	default:
		return s.Path + " § " + s.Title
	}
}

func (s Source) hasLines() bool { return s.StartLine > 0 }

// ComposeSummary joins an answer and its sources into one document: the
// summary, a blank line, then the sources section. Either half may be
// empty.
func ComposeSummary(summary string, sources []Source) string {
	summary = strings.TrimSpace(summary)
	src := Sources(sources)
	switch {
	case src == "":
		return summary
	case summary == "":
		return src
	default:
		return summary + "\n\n" + src
	}
}

// Citation renders a code location as inline code: `path#Lstart-Lend`.
// Lines of 0 mean unknown, so the fragment is omitted and the bare path is
// cited. A single line repeats itself (#L42-L42) rather than collapsing,
// so the form is uniform for anything parsing it back.
func Citation(path string, start, end int) string {
	if path == "" {
		return ""
	}
	if start <= 0 {
		return code(path)
	}
	if end < start {
		end = start
	}
	return code(fmt.Sprintf("%s#L%d-L%d", path, start, end))
}

// DeclBlock renders retrieved source as a fenced code block followed by
// its citation. lang is the fence info string ("go"); empty emits a bare
// fence.
//
// Content containing a fence line would terminate the block early — GLFM
// has no nested fences — so such content is emitted as an indented block
// instead, which cannot be interrupted.
func DeclBlock(lang, content, path string, start, end int) string {
	content = strings.TrimRight(content, "\n")
	var sb strings.Builder
	if containsFence(content) {
		for _, line := range strings.Split(content, "\n") {
			sb.WriteString("    " + line + "\n")
		}
	} else {
		sb.WriteString("```" + lang + "\n")
		sb.WriteString(content)
		sb.WriteString("\n```\n")
	}
	if cite := Citation(path, start, end); cite != "" {
		sb.WriteString("\n" + cite + "\n")
	}
	return sb.String()
}

// containsFence reports whether any line opens or closes a fence.
func containsFence(content string) bool {
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			return true
		}
	}
	return false
}

// code wraps s in inline code. A backtick inside would break the span and
// GLFM's writer is not stable across the multi-backtick delimiter form, so
// a backtick-bearing string is emitted as plain text instead.
func code(s string) string {
	if strings.Contains(s, "`") {
		return s
	}
	return "`" + s + "`"
}

// link renders a markdown link, or bare text when there is no URL. Square
// brackets in the text would end the label early, so a bracket-bearing
// label is emitted unlinked rather than malformed.
func link(text, url string) string {
	if url == "" || strings.ContainsAny(text, "[]") {
		return text
	}
	return "[" + text + "](" + url + ")"
}

// orPlaceholder keeps a list entry from rendering empty.
func orPlaceholder(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(untitled)"
	}
	return s
}
