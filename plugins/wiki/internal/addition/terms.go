package addition

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// A page may call a thing something else than the text does, and a search by meaning
// then misses it. Pages with the names and short forms of the text in them are offered
// beside what the search found.

const maxTerms = 8

// lowWords may stand in capitals at the start of a sentence and are no names.
var lowWords = strings.Fields(`a an the this that these those it its we our you your they their he she i if when
	while after before and or but so also for from with in on at to of by as is are was were be there then now
	please note all any each every some no not`)

// Terms are the names in text: capitalised words, short forms, and words joined by a
// slash or hyphen; the longest first.
func Terms(text string) []string {
	var out []string
	add := func(t string) {
		if !slices.Contains(lowWords, strings.ToLower(t)) && !slices.ContainsFunc(out, func(have string) bool { return strings.EqualFold(have, t) }) {
			out = append(out, t)
		}
	}
	letters := func(s string) bool {
		return s != "" && !strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) })
	}
	short := func(s string) bool {
		n := utf8.RuneCountInString(s)
		return n >= 2 && n <= 6 && letters(s) && s == strings.ToUpper(s)
	}
	for word := range strings.FieldsSeq(text) {
		word = strings.Trim(word, ".,;:!?()[]{}\"'`*_#")
		parts := strings.FieldsFunc(word, func(r rune) bool { return r == '/' || r == '-' })
		if len(parts) > 1 && letters(strings.Join(parts, "")) {
			add(word)
			for _, p := range parts {
				if short(p) {
					add(p)
				}
			}
			continue
		}
		first, _ := utf8.DecodeRuneInString(word)
		if short(word) || (letters(word) && unicode.IsUpper(first) && utf8.RuneCountInString(word) > 1) {
			add(word)
		}
	}
	slices.SortStableFunc(out, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	return out[:min(len(out), maxTerms)]
}

// Word matches q in a line, whatever its case, where it stands as a word: "Rick" is not
// in "tricky". With a * at either end it may be part of one.
func Word(q string) *regexp.Regexp {
	if bare := strings.Trim(q, "*"); bare != q {
		return regexp.MustCompile("(?i)" + regexp.QuoteMeta(strings.TrimSpace(bare)))
	}
	return regexp.MustCompile(`(?i)(?:^|[^\pL\pN_])` + regexp.QuoteMeta(q) + `(?:[^\pL\pN_]|$)`)
}

// WithTerms are the pages with the most different terms in them, the most first, at most
// limit.
func WithTerms(pages []Page, terms []string, limit int) []Page {
	var words []*regexp.Regexp
	for _, t := range terms {
		words = append(words, Word(t))
	}
	type found struct {
		page Page
		n    int
	}
	var out []found
	for _, p := range pages {
		n := 0
		for _, w := range words {
			if w.MatchString(p.Body) {
				n++
			}
		}
		if n > 0 {
			out = append(out, found{p, n})
		}
	}
	slices.SortFunc(out, func(a, b found) int {
		return cmp.Or(cmp.Compare(b.n, a.n), cmp.Compare(a.page.Path, b.page.Path))
	})
	var best []Page
	for _, f := range out[:min(len(out), limit)] {
		best = append(best, f.page)
	}
	return best
}
