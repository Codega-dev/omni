package addition

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// FindSpan is where needle stands in text, as text spells it: white space may differ
// in its kind and length, and the marks of emphasis and code (* _ `) may be missing on
// either side, which is what a model that copies a line gets wrong. Any other
// difference is not found.
func FindSpan(text, needle string) (span string, at int, ok bool) {
	flat, starts, ends := collapse(text)
	want, _, _ := collapse(needle)
	if want = strings.TrimSpace(want); want == "" {
		return "", 0, false
	}
	i := strings.Index(flat, want)
	if i < 0 {
		return "", 0, false
	}
	start, end := starts[i], ends[i+len(want)-1]
	return text[start:end], start, true
}

func isMark(r rune) bool { return r == '*' || r == '_' || r == '`' }

// collapse is s with every run of white space as one space and without marks, and for
// each byte of it where what it came from starts and ends in s.
func collapse(s string) (flat string, starts, ends []int) {
	var b strings.Builder
	put := func(text string, from, to int) {
		b.WriteString(text)
		for range len(text) {
			starts, ends = append(starts, from), append(ends, to)
		}
	}
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case isMark(r):
			i += size
		case unicode.IsSpace(r):
			to := i + size
			for to < len(s) {
				r, size := utf8.DecodeRuneInString(s[to:])
				if !unicode.IsSpace(r) {
					break
				}
				to += size
			}
			put(" ", i, to)
			i = to
		default:
			put(s[i:i+size], i, i+size)
			i += size
		}
	}
	return b.String(), starts, ends
}

// abbreviations end in a full stop that ends no sentence.
var abbreviations = strings.Fields(`e.g. i.e. etc. vs. no. inc. ltd. co. corp. dr. mr. ms. st. approx. fig.
	ref. u.s. u.k. min. max. sec. vol. est. dept.`)

// Sentences are the statements of a page: each sentence of a paragraph, and each
// heading, list item, quote and table row whole.
func Sentences(body string) []string {
	var out []string
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case isStructural(line):
			out = append(out, line)
		default:
			out = append(out, splitParagraph(line)...)
		}
	}
	return out
}

func isStructural(line string) bool {
	if strings.ContainsRune("#>|", rune(line[0])) || strings.HasPrefix(line, "* ") || strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "+ ") {
		return true
	}
	rest := strings.TrimLeft(line, "0123456789")
	return len(rest) < len(line) && (strings.HasPrefix(rest, ". ") || strings.HasPrefix(rest, ") "))
}

func splitParagraph(line string) []string {
	var out []string
	start := 0
	for i := 0; i < len(line); i++ {
		if !strings.ContainsRune(".!?", rune(line[i])) {
			continue
		}
		end := i + 1
		for end < len(line) && strings.ContainsRune(".!?\"')]", rune(line[end])) {
			end++
		}
		if end < len(line) && (line[end] == ' ' || line[end] == '\t') && startsSentence(line[end:]) && !isAbbreviation(line[start:end]) {
			out = append(out, strings.TrimSpace(line[start:end]))
			start = end
		}
		i = end - 1
	}
	if rest := strings.TrimSpace(line[start:]); rest != "" {
		out = append(out, rest)
	}
	return out
}

func startsSentence(rest string) bool {
	r, _ := utf8.DecodeRuneInString(strings.TrimLeftFunc(rest, unicode.IsSpace))
	return unicode.IsUpper(r) || unicode.IsDigit(r) || strings.ContainsRune("\"'([*_", r)
}

func isAbbreviation(text string) bool {
	fields := strings.Fields(strings.TrimRight(text, `"')]`))
	if len(fields) == 0 {
		return false
	}
	last := strings.ToLower(fields[len(fields)-1])
	return slices.Contains(abbreviations, last) || (len(last) == 2 && last[1] == '.' && unicode.IsLetter(rune(last[0])))
}

// normalize is s in lower case with single spaces, without the brackets of links and
// without a stop at its end.
func normalize(s string) string {
	s = strings.NewReplacer("[", "", "]", "").Replace(strings.ToLower(s))
	return strings.TrimRight(strings.Join(strings.Fields(s), " "), ".,;:")
}

// ID is an id worked out from text: the same for texts that differ only in case, space
// or the stop at the end.
func ID(text string) string {
	sum := sha256.Sum256([]byte(normalize(text)))
	return hex.EncodeToString(sum[:])[:12]
}

// cut is s in one line, of at most limit characters and "…" where it was longer.
func cut(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > limit {
		return string(r[:limit]) + "…"
	}
	return s
}
