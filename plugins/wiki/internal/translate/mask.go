package translate

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// This file keeps from the model what it must not change. Code, addresses, data and
// the like are replaced by short markers before a page is sent and put back in the
// reply. A model that never sees an address cannot invent a better one, and a picture
// held in the page as base64 costs nothing to send.

// markerRe matches a marker, "{{NT:0}}". A model may add spaces inside the braces.
var markerRe = regexp.MustCompile(`\{\{\s*NT:\s*(\d+)\s*\}\}`)

// The spans mask takes out, the ones that hold others first.
var (
	reDataURIAngle = regexp.MustCompile(`<data:[^>]*;base64,[^>]*>`)
	reDataURIBare  = regexp.MustCompile(`data:[^\s;]+;base64,[A-Za-z0-9+/=\-_]+`)
	reInlineCode   = regexp.MustCompile("`[^`\n]+`")
	// reInlineLink matches a link or an image; group 2 is the address. Group 3 takes a
	// title too: without it a link that has one would not be masked at all.
	reInlineLink = regexp.MustCompile(`(!?\[[^\]]*\]\(\s*)(<[^>\n]*>|[^)\s]+)((?:\s+(?:"[^"\n]*"|'[^'\n]*'|\([^)\n]*\)))?\s*\))`)
	reRefDefURL  = regexp.MustCompile(`(?m)^(\s*\[[^\]]+\]:\s*)(\S+)(.*)$`)
	reBareURL    = regexp.MustCompile(`https?://[^\s)>\]]+`)
	// reItalicSpan matches *text*, group 2 with its markers, and never bold. The \w*
	// takes letters stuck to the closing marker ("*butto*n"): a marker followed by a
	// bare letter comes back without the letter.
	reItalicSpan       = regexp.MustCompile(`(^|[^*\w])(\*[^*\s](?:[^*\n]*[^*\s])?\*\w*)`)
	reItalicUnderscore = regexp.MustCompile(`(^|[^_\w])(_[^_\s](?:[^_\n]*[^_\s])?_\w*)`)
	// reEmphasisTrailingPunct splits "*Harbour log.*" into the term and the full stop.
	reEmphasisTrailingPunct = regexp.MustCompile(`^([*_])(.*[^\s*_])([.,:;!?]+)([*_])$`)
	reHasLetter             = regexp.MustCompile(`\pL`)
	// reIconSpan matches an HTML element with an icon class. Its text names the icon.
	reIconSpan = regexp.MustCompile(`(?is)<span[^>]*class="[^"]*icon[^"]*"[^>]*>.*?</span>`)
	// reLinkTitle matches the quoted title of a link or an image, which may size it.
	reLinkTitle = regexp.MustCompile(`(?:!?\[[^\]]*\]\([^)\n]*?\s)("[^"\n]*"|'[^'\n]*'|\([^)\n]*\))\s*\)`)
)

// replaceFences puts every fenced code block of s, with its fences, through replace. A
// fence ends at one of its own character that is at least as long, so a longer fence
// may hold a shorter one; one that is never closed runs to the end.
func replaceFences(s string, replace func(string) string) string {
	var out strings.Builder
	var block strings.Builder
	marker, width := byte(0), 0
	for _, line := range strings.SplitAfter(s, "\n") {
		c, n, info := fenceLine(line)
		switch {
		case width == 0 && n > 0 && !(c == '`' && strings.Contains(info, "`")):
			marker, width = c, n
			indent := len(line) - len(strings.TrimLeft(line, " \t"))
			out.WriteString(line[:indent])
			block.WriteString(line[indent:])
		case width == 0:
			out.WriteString(line)
		case c == marker && n >= width && info == "":
			end := len(strings.TrimRight(line, "\r\n"))
			block.WriteString(line[:end])
			out.WriteString(replace(block.String()) + line[end:])
			block.Reset()
			width = 0
		default:
			block.WriteString(line)
		}
	}
	if block.Len() > 0 {
		text := strings.TrimRight(block.String(), "\n")
		out.WriteString(replace(text) + block.String()[len(text):])
	}
	return out.String()
}

// fenceLine reads a line of three or more backquotes or tildes: the character, how
// many, and what follows them. n is 0 for any other line.
func fenceLine(line string) (c byte, n int, info string) {
	t := strings.TrimSpace(line)
	if len(t) < 3 || t[0] != '`' && t[0] != '~' {
		return 0, 0, ""
	}
	for n < len(t) && t[n] == t[0] {
		n++
	}
	if n < 3 {
		return 0, 0, ""
	}
	return t[0], n, strings.TrimSpace(t[n:])
}

// proseSpanMinWords and proseSpanMinHits say when words in italics are a sentence and
// not a name: at least ten of them, two of them words that no label is made of.
const (
	proseSpanMinWords = 10
	proseSpanMinHits  = 2
)

// proseWords are English words that sentences have and lists of labels do not.
var proseWords = wordSet(`the that which when you your may will can must should is are be been
	allows enables causes cause with from this these it its if while into about`)

var reProseWord = regexp.MustCompile(`[A-Za-z']+`)

// isProseSpan reports whether a span of italics is a sentence somebody stressed. Where
// italics mark names to keep, a stressed sentence would stay untranslated, and no check
// would see it: the page is whole and the words are where they were.
//
// **invariant:** when in doubt it is a name. The words are English, so a source in
// another language keeps every span.
func isProseSpan(span string) bool {
	words := reProseWord.FindAllString(strings.Trim(span, "*_"), -1)
	if len(words) < proseSpanMinWords {
		return false
	}
	seen := map[string]bool{}
	for _, w := range words {
		if lw := strings.ToLower(w); proseWords[lw] {
			seen[lw] = true
		}
	}
	return len(seen) >= proseSpanMinHits
}

// splitEmphasisPunctuation takes the punctuation out of a span of italics:
// "*Harbour log.*" is "*Harbour log*" and ".". Inside a marker the full stop would go
// wherever the marker goes, which in another word order is the middle of a sentence.
func splitEmphasisPunctuation(span string) (core, trailing string) {
	m := reEmphasisTrailingPunct.FindStringSubmatch(span)
	if m == nil || m[1] != m[4] || !reHasLetter.MatchString(m[2]) {
		return span, ""
	}
	return m[1] + m[2] + m[4], m[3]
}

// mask replaces every span that must come back unchanged by a marker: fenced and
// inline code, icon elements, base64 data, and the addresses and titles of links,
// images and reference definitions. With rules that keep italics (Rules.KeepItalics)
// it masks those too, except a term the rules translate and a whole sentence. spans
// are the originals, in the order of the markers.
func mask(content string, rules Rules) (masked string, spans []string) {
	hold := func(orig string) string {
		spans = append(spans, orig)
		return fmt.Sprintf("{{NT:%d}}", len(spans)-1)
	}
	// whole masks a span that may hold spans already masked, such as data in code, as
	// one: restore puts back one level.
	whole := func(orig string) string {
		full, _ := restore(orig, spans)
		return hold(full)
	}
	add := func(orig string) string {
		if markerRe.MatchString(orig) {
			return orig
		}
		return hold(orig)
	}
	// First what the page itself writes like a marker, which is its text.
	content = markerRe.ReplaceAllStringFunc(content, hold)
	content = replaceFences(content, whole)
	for _, re := range []*regexp.Regexp{reIconSpan, reDataURIAngle, reDataURIBare, reInlineCode} {
		content = re.ReplaceAllStringFunc(content, whole)
	}
	if rules.KeepItalics {
		// Before the links, so that a link whose text is such a name keeps it.
		italic := func(span string) string {
			core, trailing := splitEmphasisPunctuation(span)
			if rules.TranslatesTerm(core) || isProseSpan(core) {
				return core + trailing
			}
			return add(core) + trailing
		}
		content = replaceGroup(content, reItalicSpan, 2, italic)
		content = replaceGroup(content, reItalicUnderscore, 2, italic)
	}
	content = replaceGroup(content, reInlineLink, 2, add)
	content = replaceGroup(content, reRefDefURL, 2, add)
	content = replaceGroup(content, reLinkTitle, 1, add)
	content = reBareURL.ReplaceAllStringFunc(content, add)

	// Number them as they stand in the text, and drop those inside another.
	var kept []string
	content = markerRe.ReplaceAllStringFunc(content, func(m string) string {
		kept = append(kept, spans[markerIndex(m)])
		return fmt.Sprintf("{{NT:%d}}", len(kept)-1)
	})
	return content, kept
}

// markerIndex is the number in a marker, -1 for one too large to be a number.
func markerIndex(marker string) int {
	n, err := strconv.Atoi(markerRe.FindStringSubmatch(marker)[1])
	if err != nil {
		return -1
	}
	return n
}

// restore puts the spans mask took out back into a reply. A marker that stands for no
// span stays as it is (checkMarkers reports it).
//
// **Ensures:** lost are the spans whose marker is not in s, in order.
func restore(s string, spans []string) (out string, lost []string) {
	used := make([]bool, len(spans))
	out = markerRe.ReplaceAllStringFunc(s, func(m string) string {
		i := markerIndex(m)
		if i < 0 || i >= len(spans) {
			return m
		}
		used[i] = true
		return spans[i]
	})
	for i, ok := range used {
		if !ok {
			lost = append(lost, spans[i])
		}
	}
	return out, lost
}

// lostSpans reports the spans a reply did not give back. They are structure: what is
// gone is not in the page for a reader to miss, and an address in its place that looks
// right is worse than none. offset is the number of lines of front matter.
func lostSpans(lost []string, offset int) []Issue {
	issues := make([]Issue, 0, len(lost))
	for _, span := range lost {
		span = shorten(span, 60)
		issues = append(issues, Issue{
			Kind:       Structure,
			Line:       offset + 1,
			SourceHint: span,
			Message:    fmt.Sprintf("the translation lost %q, which has to stay as it is in the source", span),
		})
	}
	return issues
}

// replaceGroup puts one capture group of every match of re through replace and leaves
// the rest of s alone. It goes by position, so "[/docs](/docs)" keeps its text.
func replaceGroup(s string, re *regexp.Regexp, group int, replace func(string) string) string {
	locs := re.FindAllStringSubmatchIndex(s, -1)
	if locs == nil {
		return s
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		start, end := loc[2*group], loc[2*group+1]
		if start < last {
			continue
		}
		b.WriteString(s[last:start])
		b.WriteString(replace(s[start:end]))
		last = end
	}
	b.WriteString(s[last:])
	return b.String()
}
