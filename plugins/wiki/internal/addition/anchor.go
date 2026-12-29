package addition

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// An anchor is the line (or lines) of a page that new text follows, or that a replace
// rewrites. A model proposes it; what is used is always the page's own text.
// The messages of the errors here are read by the model, which gets to try again.

// Limits of the text a replace may rewrite, so that what a person has to compare stays
// small.
const (
	maxReplaceLines = 6
	maxReplaceBytes = 800
)

// verifyAnchor finds the lines of body that proposed was copied from.
//
// **Ensures:** anchor is whole lines of body, less the space around them, starts at at,
// stands there alone, and is a place text can follow.
// **On text that is not there, is there twice, or is in a code block, a table's
// separator or a line without words:** an error that says so.
func verifyAnchor(body, proposed string) (anchor string, at int, err error) {
	if strings.TrimSpace(proposed) == "" {
		return "", 0, errors.New("no anchor text was given")
	}
	span, at, ok := FindSpan(body, proposed)
	if !ok {
		return "", 0, errors.New("the anchor does not appear in the page")
	}
	if _, _, again := FindSpan(body[at+len(span):], proposed); again {
		return "", 0, errors.New("the anchor appears more than once in the page, so it does not identify a place")
	}
	// Whole lines, so that an insertion never splits one: a copy of "## **Edge**"
	// without its marks ends before the last of them.
	end := at + len(strings.TrimRight(span, " \t\r\n"))
	at = strings.LastIndexByte(body[:at], '\n') + 1
	if nl := strings.IndexByte(body[end:], '\n'); nl >= 0 {
		end += nl
	} else {
		end = len(body)
	}
	anchor = strings.TrimLeft(body[at:end], " \t\r")
	at = end - len(anchor)
	anchor = strings.TrimRight(anchor, " \t\r")

	lines, from := strings.Split(body, "\n"), lineOf(body, at)
	to := from + strings.Count(anchor, "\n")
	fenced := fencedLines(lines)
	for i := from; i <= to; i++ {
		if fenced[i] {
			return "", 0, errors.New("the anchor is inside a code block; anchor on a line outside the code block")
		}
	}
	if isSeparator(lines[to]) {
		return "", 0, errors.New("the anchor is a table's separator row; anchor on a row with content")
	}
	if !strings.ContainsFunc(anchor, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return "", 0, errors.New("the anchor has no words in it; anchor on a line of text")
	}
	return anchor, at, nil
}

func lineOf(text string, at int) int { return strings.Count(text[:at], "\n") }

// fencedLines marks the lines of fenced code blocks, the fences too.
func fencedLines(lines []string) []bool {
	out := make([]bool, len(lines))
	fence := ""
	for i, line := range lines {
		t := strings.TrimSpace(line)
		run := t[:len(t)-len(strings.TrimLeft(t, "`"))]
		if run == "" {
			run = t[:len(t)-len(strings.TrimLeft(t, "~"))]
		}
		switch {
		case fence != "":
			out[i] = true
			if len(run) >= len(fence) && run[0] == fence[0] && run == t {
				fence = ""
			}
		case len(run) >= 3 && (run[0] == '~' || !strings.Contains(t[len(run):], "`")):
			out[i], fence = true, run
		}
	}
	return out
}

// fitAnchor moves an anchor in a table to where insertion can go: a row with the
// table's columns follows the anchor, anything else follows the table's last row.
//
// **Requires:** anchor and at are verifyAnchor's.
func fitAnchor(body, anchor string, at int, insertion string) (string, int, error) {
	insertion = strings.TrimSpace(insertion)
	row := lastLine(anchor)
	if insertion == "" || !isRow(row) {
		return anchor, at, nil
	}
	if isRow(firstLine(insertion)) {
		for line := range strings.SplitSeq(insertion, "\n") {
			if !isRow(line) {
				break
			}
			if isSeparator(line) {
				return "", 0, errors.New("the insertion repeats a table separator; insert only the new rows")
			}
			if got, want := cells(line), cells(row); got != want {
				return "", 0, fmt.Errorf("the new table row has %d columns but the table has %d", got, want)
			}
		}
		return anchor, at, nil
	}
	lines := strings.Split(body, "\n")
	first := lineOf(body, at) + strings.Count(anchor, "\n")
	last := first
	for last+1 < len(lines) && isRow(lines[last+1]) {
		last++
	}
	if last == first {
		return anchor, at, nil
	}
	return verifyAnchor(body, lines[last])
}

// checkReplace refuses a replace whose proposed anchor covers part of a line, whose
// anchor is too long, or that changes nothing. The new text was written for what was
// proposed, so the rest of a line would be lost.
//
// **Requires:** anchor is what verifyAnchor made of proposed.
func checkReplace(anchor, proposed, replacement string) error {
	if squash(anchor) != squash(proposed) || !sameEdges(anchor, proposed) {
		return errors.New("the anchor does not cover whole lines; copy the whole line, from its first character through its last character")
	}
	lines := 0
	for line := range strings.SplitSeq(anchor, "\n") {
		if strings.TrimSpace(line) != "" {
			lines++
		}
	}
	switch {
	case len(anchor) > maxReplaceBytes:
		return fmt.Errorf("the anchor to replace is %d bytes; the limit is %d: choose the smallest span that contains what changes", len(anchor), maxReplaceBytes)
	case lines > maxReplaceLines:
		return fmt.Errorf("the anchor to replace is %d lines; the limit is %d: choose the smallest span that contains what changes", lines, maxReplaceLines)
	case strings.TrimSpace(replacement) == "":
		return errors.New("the replacement is empty")
	case strings.TrimSpace(replacement) == strings.TrimSpace(anchor):
		return errors.New("the replacement is identical to the text it replaces")
	}
	return nil
}

// squash is s in single spaces and without marks.
func squash(s string) string {
	flat, _, _ := collapse(s)
	return strings.TrimSpace(flat)
}

// sameEdges reports whether a and b start and end with the same marks of emphasis.
func sameEdges(a, b string) bool {
	edge := func(s string) (string, string) {
		s = strings.TrimSpace(s)
		return s[:len(s)-len(strings.TrimLeftFunc(s, isMark))], s[len(strings.TrimRightFunc(s, isMark)):]
	}
	al, at := edge(a)
	bl, bt := edge(b)
	return al == bl && at == bt
}

// joined is anchor followed by insertion: the next line for a row after a row or an
// item after an item, which a blank line would end, else a new paragraph. A hard break
// at the anchor's end goes, as it would be a backslash there.
func joined(anchor, insertion string) string {
	last, first := lastLine(anchor), firstLine(insertion)
	between := "\n\n"
	if (isRow(last) && isRow(first)) || (isItem(last) && isItem(first)) {
		between = "\n"
	}
	return strings.TrimSuffix(anchor, `\`) + between + insertion
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(line)
}

func lastLine(s string) string {
	s = strings.TrimRight(s, " \t\r\n")
	return s[strings.LastIndexByte(s, '\n')+1:]
}

var (
	itemRE      = regexp.MustCompile(`^\s*(?:[*+-]|\d{1,9}[.)])\s+\S`)
	separatorRE = regexp.MustCompile(`^\s*\|?\s*:?-+:?\s*(?:\|\s*:?-+:?\s*)*\|?\s*$`)
)

func isItem(line string) bool { return itemRE.MatchString(line) }

// isRow reports whether line is a table row with its outer bars.
func isRow(line string) bool {
	t := strings.TrimSpace(line)
	return len(t) >= 2 && t[0] == '|' && t[len(t)-1] == '|'
}

func isSeparator(line string) bool {
	return strings.Contains(line, "|") && separatorRE.MatchString(line)
}

// cells is how many cells a row has.
func cells(row string) int {
	t := strings.TrimSpace(row)
	return strings.Count(strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(t, "|"), "|"), `\|`, ""), "|") + 1
}
