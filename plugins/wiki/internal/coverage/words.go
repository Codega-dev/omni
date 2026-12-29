package coverage

import (
	"cmp"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"example.com/omni-plugin-wiki/internal/addition"
)

// A search by meaning ranks a passage by what it is mostly about, so a fact stated in
// passing under another heading stays out of it however the fact is worded. There the
// words themselves are the better handle, the rarer the better.

const (
	// maxCandidates is how many words of a fact are looked for, and maxPhrases how many
	// of them may be two words that stand together.
	maxCandidates, maxPhrases = 5, 2
	// commonPages is on how many pages a word is too common to pick a page by. It then
	// only adds weight. fewPages is the least a word's weight is worked out from: one
	// that is on a single page may only be an odd wording.
	commonPages, fewPages = 80, 5
	// maxRare is how many of the rarer words count.
	maxRare = 4
	// wordSections is how many sections a fact gets, each of at most sectionSize bytes.
	wordSections, sectionSize = 2, 1500
	// near is how close two words in a line count as said together, in bytes.
	near = 40
)

// ordinary are words that say nothing of what a fact is about.
var ordinary = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`a an the and or but if then than that this these those there here it its they
		their them he she his her we our us you your i my is are was were be been being am as at by for from in into
		of off on onto out over to up down under with within without about across between through during before after
		can may will would could should must need needs needed do does did done has have had not no nor so such other
		others more most less least only both either each every any all some many much few which who whom whose what
		where when how why while because via per using use used uses based also well etc e.g i.e like same different
		new existing current able part available provide provides provided support supports supported allow allows
		allowed include includes including included platform platforms system systems solution solutions product
		products feature features user users data information service services process processes ensure ensures ensured
		perform performs performed performing offer offers offered make makes made occur occurs occurred happen happens
		deliver delivers delivered enable enables enabled require requires required generally typically usually cannot
		always never`) {
		m[w] = true
	}
	return m
}()

// term is a word or two of a fact, and the queries (addition.Word) that find it.
type term struct {
	text    string
	queries []string
	strong  bool // a number, a name, a compound or a phrase
}

// joinable are first parts written both ways: "onsite" and "on-site".
var joinable = []string{"on", "off", "pre", "post", "non", "multi", "self"}

// termsOf picks what to look for: what has a digit in it, names and compounds, then two
// words that stand together, then longer ordinary words by their stem, longest first.
func termsOf(fact string) []term {
	var words []string // "" where nothing usable stands
	for i, w := range strings.Fields(fact) {
		w = strings.Trim(w, ".,;:!?()[]{}\"'`*_#“”‘’")
		w = strings.TrimSuffix(strings.TrimSuffix(w, "'s"), "’s")
		if i == 0 && !named(w) {
			w = strings.ToLower(w) // a capital that only starts the sentence
		}
		if ordinary[strings.ToLower(w)] {
			w = ""
		}
		words = append(words, w)
	}
	var strong, phrases, weak []term
	have := map[string]bool{}
	add := func(list *[]term, text string, queries ...string) {
		if key := strings.ToLower(text); !have[key] {
			have[key] = true
			*list = append(*list, term{text, queries, list != &weak})
		}
	}
	lower := func(w string, least int) bool {
		return len(w) >= least && strings.IndexFunc(w, func(r rune) bool { return !unicode.IsLower(r) }) < 0
	}
	for i, w := range words {
		parts := strings.FieldsFunc(w, func(r rune) bool { return r == '-' || r == '/' })
		switch {
		case w == "":
		case i+1 < len(words) && lower(w, 4) && lower(words[i+1], 4) && !strings.HasSuffix(w, "ly"):
			add(&phrases, w+" "+words[i+1], w+" "+words[i+1])
		case strings.ContainsAny(w, "0123456789"), named(w), i > 0 && capital(w):
			add(&strong, w, w)
		case len(parts) > 1:
			queries := []string{w}
			if len(parts) == 2 && slices.Contains(joinable, strings.ToLower(parts[0])) {
				queries = append(queries, parts[0]+parts[1])
			}
			add(&strong, w, queries...)
		}
	}
	for _, w := range words {
		if !lower(w, 5) {
			continue
		}
		queries := []string{"*" + stem(w) + "*"}
		for _, p := range joinable {
			if rest, ok := strings.CutPrefix(w, p); ok && len(rest) >= 4 {
				queries = append(queries, p+"-"+rest)
				break
			}
		}
		add(&weak, w, queries...)
	}
	slices.SortStableFunc(weak, func(a, b term) int { return len(b.text) - len(a.text) })
	out := append(append(strong, phrases[:min(len(phrases), maxPhrases)]...), weak...)
	return out[:min(len(out), maxCandidates)]
}

// named reports a word with two capitals, such as AWS or SaaS.
func named(w string) bool {
	n := 0
	for _, r := range w {
		if !unicode.IsLetter(r) {
			return false
		}
		if unicode.IsUpper(r) {
			n++
		}
	}
	return n >= 2
}

func capital(w string) bool {
	r := []rune(w)
	return len(r) >= 3 && unicode.IsUpper(r[0]) && !strings.ContainsAny(w, "-/")
}

// stem is w without a common ending, so that "backups" finds "backup".
func stem(w string) string {
	for _, end := range []string{"ing", "ed", "es", "s", "ly"} {
		if s, ok := strings.CutSuffix(w, end); ok && len(s) >= 4 {
			return s
		}
	}
	return w
}

// Page is a page to look in.
type Page struct {
	Path, Link, Title, Body string
}

// weighed is a term with what finds it and how much it counts.
type weighed struct {
	res    []*regexp.Regexp
	weight float64
	rare   bool
}

func (w weighed) at(text string) []int {
	for _, re := range w.res {
		if at := re.FindStringIndex(text); at != nil {
			return at
		}
	}
	return nil
}

// InWords finds the sections that have the most of a fact's rarer words, best first.
//
// **Ensures:** at most wordSections passages, each of a section that has a rare word of
// the fact and, unless there is only one to be had, a second word of it.
func InWords(fact string, pages []Page) []Passage {
	var terms, common []weighed
	for _, t := range termsOf(fact) {
		w := weighed{}
		for _, q := range t.queries {
			w.res = append(w.res, addition.Word(q))
		}
		on := 0
		for _, p := range pages {
			if w.at(p.Body) != nil {
				on++
			}
		}
		if on == 0 {
			continue
		}
		w.weight = math.Log(1 + commonPages/float64(max(on, fewPages)))
		if t.strong {
			w.weight *= 1.5
		}
		if w.rare = on <= commonPages; w.rare {
			terms = append(terms, w)
		} else {
			common = append(common, w)
		}
	}
	if len(terms) == 0 {
		return nil
	}
	slices.SortStableFunc(terms, func(a, b weighed) int { return cmp.Compare(b.weight, a.weight) })
	terms = append(terms[:min(len(terms), maxRare)], common...)
	need := min(2, len(terms))

	type scored struct {
		Passage
		score float64
	}
	var out []scored
	for _, p := range pages {
		if !slices.ContainsFunc(terms, func(w weighed) bool { return w.rare && w.at(p.Body) != nil }) {
			continue
		}
		for _, s := range sections(p) {
			score, n, rare := 0.0, 0, false
			for _, w := range terms {
				if w.at(s.Text) != nil {
					score, n, rare = score+w.weight, n+1, rare || w.rare
				}
			}
			if !rare || n < need {
				continue
			}
			lines, best, bestScore := strings.Split(s.Text, "\n"), 0, -1.0
			for i, line := range lines {
				if ls := lineScore(line, terms); ls > bestScore {
					best, bestScore = i, ls
				}
			}
			s.Text, s.Keyword = window(lines, best), true
			out = append(out, scored{s, score + bestScore})
		}
	}
	slices.SortStableFunc(out, func(a, b scored) int { return cmp.Compare(b.score, a.score) })
	var top []Passage
	for _, s := range out[:min(len(out), wordSections)] {
		top = append(top, s.Passage)
	}
	return top
}

// lineScore is what the terms in line weigh, twice that when two stand together.
func lineScore(line string, terms []weighed) float64 {
	score := 0.0
	var at [][]int
	for _, w := range terms {
		if a := w.at(line); a != nil {
			score += w.weight
			at = append(at, a)
		}
	}
	for i, a := range at {
		for _, b := range at[i+1:] {
			if max(a[0], b[0])-min(a[1], b[1]) <= near {
				return 2 * score
			}
		}
	}
	return score
}

var headingRE = regexp.MustCompile(`^#{1,6}[ \t]+(.+?)[ \t#]*$`)

// sections are the parts of a page between its headings, each with its own.
func sections(p Page) []Passage {
	var out []Passage
	var lines []string
	name := p.Title
	flush := func() {
		if text := strings.TrimSpace(strings.Join(lines, "\n")); text != "" {
			out = append(out, Passage{Path: p.Path, Link: p.Link, Section: name, Text: text})
		}
		lines = nil
	}
	fence := ""
	for _, line := range strings.Split(p.Body, "\n") {
		bare := strings.TrimSpace(line)
		switch m := headingRE.FindStringSubmatch(line); {
		case fence != "":
			if strings.HasPrefix(bare, fence) {
				fence = ""
			}
		case strings.HasPrefix(bare, "```"), strings.HasPrefix(bare, "~~~"):
			fence = bare[:3]
		case m != nil:
			flush()
			if name = p.Title; !strings.EqualFold(m[1], p.Title) {
				name += ": " + m[1]
			}
		}
		lines = append(lines, line)
	}
	flush()
	return out
}

// window is the section of lines, and when that is over sectionSize its first line and
// what fits around the line at best.
func window(lines []string, best int) string {
	if whole := strings.Join(lines, "\n"); len(whole) <= sectionSize {
		return whole
	}
	out, size := lines[0], len(lines[0])
	for i := max(1, best-2); i < len(lines); i++ {
		if size += 1 + len(lines[i]); size > sectionSize {
			if i > best {
				break
			}
		}
		out += "\n" + lines[i]
	}
	return clip(out, sectionSize)
}
