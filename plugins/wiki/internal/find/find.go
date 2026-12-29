// Package find looks through pages of markdown for words, and shows what it found as a
// person reads it: by section, in plain text, with the places marked.
package find

import (
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ricochet2200/glimmer/anchors"
)

// Section is a heading of a page with the text under it, up to the next heading. The text
// before the first heading is a section with no title, and no ID.
type Section struct {
	Title string
	Trail []string // the titles of the headings it is under, the outermost first
	ID    string   // what a link to it ends in, without the #
	Line  int      // of the heading, from 1
	Lines []string // the text, without the heading
}

var heading = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*?))?(?:[ \t]+#+)?[ \t]*$`)

// Sections takes a page apart at its headings. A # in a code block is none.
//
// **Ensures:** ID is the heading's anchor by the reader's rule, which is package anchors'.
func Sections(body string) []Section {
	out := []Section{{Line: 1}}
	above := make([]string, 6)
	var names anchors.Namer
	fence := ""
	for i, line := range strings.Split(body, "\n") {
		if f := fenceOf(line); f != "" && fence == "" {
			fence = f
		} else if f != "" && f[0] == fence[0] && len(f) >= len(fence) && strings.TrimSpace(line) == f {
			fence = ""
		} else if m := heading.FindStringSubmatch(line); m != nil && fence == "" {
			level := len(m[1])
			s := Section{Title: Plain(m[2]), Line: i + 1}
			for _, t := range above[:level-1] {
				if t != "" {
					s.Trail = append(s.Trail, t)
				}
			}
			above[level-1] = s.Title
			clear(above[level:])
			s.ID = names.Name(s.Title)
			out = append(out, s)
			continue
		}
		last := &out[len(out)-1]
		last.Lines = append(last.Lines, line)
	}
	if len(strings.TrimSpace(strings.Join(out[0].Lines, ""))) == 0 {
		out = out[1:]
	}
	return out
}

// fenceOf is the run of ` or ~ that a line of a code block's edge starts with, else "".
func fenceOf(line string) string {
	t := strings.TrimLeft(line, " ")
	if len(line)-len(t) > 3 || len(t) < 3 || t[0] != '`' && t[0] != '~' {
		return ""
	}
	if f := t[:len(t)-len(strings.TrimLeft(t, t[:1]))]; len(f) >= 3 {
		return f
	}
	return ""
}

var (
	// A picture and a link, with an address that may hold one pair of brackets.
	image = regexp.MustCompile(`!\[([^\]]*)\]\((?:[^()\n]|\([^()\n]*\))*\)`)
	link  = regexp.MustCompile(`\[([^\]]*)\]\((?:[^()\n]|\([^()\n]*\))*\)`)
	tag   = regexp.MustCompile(`</?[A-Za-z][^>\n]*>|<!--.*?-->`)
	// A line that only draws: a table's rule, a thematic break, the edge of a code block.
	rule    = regexp.MustCompile("^[ \\t]*(?:[-|: \\t]*---?[-|: \\t]*|[*_][ *_]{2,}|(?:`{3,}|~{3,}).*)$")
	lead    = regexp.MustCompile(`^[ \t]*(?:>[ \t]?)*(?:[-*+][ \t]+(?:\[[ xX]\][ \t]+)?|\d+[.)][ \t]+)?`)
	strong  = regexp.MustCompile("\\*\\*|~~|`+|\\*")
	escaped = regexp.MustCompile(`\\([!-/:-@\[-` + "`" + `{-~])`)
	spaces  = regexp.MustCompile(`[ \t\x{a0}]+`)
	// The word marks _ and __ at the edges of words only: a name such as max_rows has them
	// inside.
	under = regexp.MustCompile(`(^|[^\pL\pN_])_{1,2}([^_\n]+?)_{1,2}($|[^\pL\pN_])`)
)

// kept is where Plain keeps escaped characters meanwhile, in Unicode's private use area.
const kept = '\uF100'

// Plain is a line of markdown as a person reads it. A picture is its description, a link
// its text, a table's row its cells, and a line that only draws something is empty.
func Plain(line string) string {
	if rule.MatchString(line) {
		return ""
	}
	line = image.ReplaceAllString(line, "$1")
	line = link.ReplaceAllString(line, "$1")
	line = tag.ReplaceAllString(line, " ")
	if t := strings.TrimSpace(line); strings.HasPrefix(t, "|") && strings.HasSuffix(t, "|") && len(t) > 1 {
		line = strings.ReplaceAll(t[1:len(t)-1], " | ", " · ")
	}
	line = strings.TrimLeft(lead.ReplaceAllString(line, ""), "# ")
	// A mark with a backslash before it is a character: out of the way while marks go.
	line = escaped.ReplaceAllStringFunc(line, func(m string) string { return string(kept + rune(m[1])) })
	line = strong.ReplaceAllString(line, "")
	for range 2 { // two words side by side share the space between them
		line = under.ReplaceAllString(line, "$1$2$3")
	}
	line = strings.Map(func(r rune) rune {
		if r >= kept && r < kept+0x80 {
			return r - kept
		}
		return r
	}, line)
	return strings.TrimSpace(spaces.ReplaceAllString(line, " "))
}

// Term is what somebody typed to find a text by its words.
type Term struct {
	re *regexp.Regexp // nil finds nothing
	// whole asks for whole words: what stands beside a place is no letter, digit or "_".
	whole bool
}

// NewTerm reads what was typed. It is found as whole words, in any case: "rick" is not in
// "tricky". With a * anywhere it is found inside words too.
//
// **On nothing to look for:** an error.
func NewTerm(typed string) (Term, error) {
	text := strings.TrimSpace(typed)
	inside := strings.Contains(text, "*")
	text = strings.TrimSpace(strings.ReplaceAll(text, "*", ""))
	if text == "" {
		return Term{}, errors.New("there is nothing to look for")
	}
	return term([]string{text}, !inside), nil
}

// Words is a term that is each word of a question by itself, but for the short ones, which
// are "the" and "how" more often than what is asked about: less than four letters, unless
// there is a capital or a digit after the first ("VHF", "B2"). When that leaves nothing,
// words of three letters are in it, and when that does too, it finds nothing.
func Words(question string) Term {
	words := strings.FieldsFunc(question, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' })
	telling := func(r rune) bool { return unicode.IsUpper(r) || unicode.IsDigit(r) }
	var keep, short []string
	for _, w := range words {
		_, first := utf8.DecodeRuneInString(w)
		switch n := utf8.RuneCountInString(w); {
		case n >= 4 || strings.ContainsFunc(w[first:], telling):
			keep = append(keep, w)
		case n == 3:
			short = append(short, w)
		}
	}
	if len(keep) == 0 {
		keep = short
	}
	if len(keep) == 0 {
		return Term{}
	}
	return term(keep, true)
}

func term(texts []string, whole bool) Term {
	for i, t := range texts {
		texts[i] = regexp.QuoteMeta(t)
	}
	re := regexp.MustCompile("(?i)" + strings.Join(texts, "|"))
	re.Longest()
	return Term{re, whole}
}

// next is the first place of the term in text from at on.
func (t Term) next(text string, at int) (from, to int, ok bool) {
	for t.re != nil && at < len(text) {
		m := t.re.FindStringIndex(text[at:])
		if m == nil {
			break
		}
		from, to = at+m[0], at+m[1]
		before, _ := utf8.DecodeLastRuneInString(text[:from])
		after, _ := utf8.DecodeRuneInString(text[to:])
		if !t.whole || !wordRune(before) && !wordRune(after) {
			return from, to, true
		}
		_, n := utf8.DecodeRuneInString(text[from:])
		at = from + n
	}
	return 0, 0, false
}

// In reports whether the term is in text.
func (t Term) In(text string) bool { _, _, ok := t.next(text, 0); return ok }

// Marks are the places of the term in text, as from and to in bytes.
func (t Term) Marks(text string) [][2]int {
	var out [][2]int
	for at := 0; ; {
		from, to, ok := t.next(text, at)
		if !ok {
			return out
		}
		out, at = append(out, [2]int{from, to}), to
	}
}

func wordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) }

// Excerpt is about most bytes of text around the first place of the term, or its start
// when the term is not in it, cut between words and with "…" where something is left out.
func (t Term) Excerpt(text string, most int) (string, [][2]int) {
	from := 0
	if m := t.Marks(text); len(m) > 0 && len(text) > most {
		// A third of the room is for what comes before.
		from = max(0, min(m[0][0]-most/3, len(text)-most))
	}
	to := min(len(text), from+most)
	if from > 0 {
		if i := strings.IndexByte(text[from:to], ' '); i >= 0 && i < most/4 {
			from += i + 1
		}
		for !utf8.RuneStart(text[from]) {
			from++
		}
	}
	if to < len(text) {
		if i := strings.LastIndexByte(text[from:to], ' '); i > most/2 {
			to = from + i
		}
		for !utf8.RuneStart(text[to]) {
			to--
		}
	}
	out := text[from:to]
	if from > 0 {
		out = "… " + out
	}
	if to < len(text) {
		out += " …"
	}
	return out, t.Marks(out)
}
