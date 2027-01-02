package addition

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Does the wiki already say this? The words of the new text are looked for in every
// statement of the pages it might go on. What is found is reported and stops nothing.
//
// Words in common cannot tell a repeat from a page that gives another number, which
// shares nearly every word with the new text. So a hit says what the overlap is: only
// the model may call two statements the same, a figure or a negation that differs is a
// possible conflict, and all else is similar text for a person to read.

// Relation is what an existing statement is to the new text.
type Relation string

const (
	Same     Relation = "same"
	Conflict Relation = "conflict"
	Similar  Relation = "similar"
)

// The thresholds are shares of the new text's words found in a statement.
const (
	// repeatShare is low enough to catch a rewording: a repeat that is missed drifts
	// from the first for ever, one reported wrongly costs a glance.
	repeatShare = 0.75
	// nearbyShare holds in the section the text goes in, where the same overlap means
	// more.
	nearbyShare = 0.4
	// conflictShare is lower than repeatShare because the disagreement itself takes
	// words out of the overlap.
	conflictShare = 0.6
	// subjectShare is how much of the other words must agree before another figure is a
	// conflict and not another subject.
	subjectShare = 0.8
	// minWords keeps "Contact support." from matching half the wiki.
	minWords = 5
)

// Hit is a statement of a page that overlaps the new text.
type Hit struct {
	Path       string   `json:"path"`
	Title      string   `json:"title"`
	Link       string   `json:"link"`
	Existing   string   `json:"existing"`
	Similarity float64  `json:"similarity"`
	Relation   Relation `json:"relation"`
}

func hitOn(p *Page, existing string, similarity float64, rel Relation) Hit {
	return Hit{Path: p.Path, Title: p.Title, Link: p.Link, Existing: existing, Similarity: similarity, Relation: rel}
}

// Existing is the statement of each page that overlaps text the most, for the pages
// that have one over the bar.
func Existing(text string, pages []Page) []Hit {
	want := wordsOf(text)
	if len(want) < minWords {
		return nil
	}
	var out []Hit
	for i := range pages {
		var best Hit
		for _, sentence := range Sentences(pages[i].Body) {
			have := wordsOf(sentence)
			score := share(want, have)
			if score <= best.Similarity {
				continue
			}
			rel := relation(want, have)
			if score >= repeatShare || (score >= conflictShare && rel == Conflict) {
				best = hitOn(&pages[i], sentence, score, rel)
			}
		}
		if best.Existing != "" {
			out = append(out, best)
		}
	}
	return out
}

// nearby is the statement that overlaps text the most in the section around at, less
// the anchor itself; "" when none is over the lower bar.
func nearby(body string, at int, anchor, text string) (existing string, similarity float64) {
	want := wordsOf(text)
	if len(want) < minWords {
		return "", 0
	}
	for _, sentence := range Sentences(sectionAround(body, at)) {
		if sentence == strings.TrimSpace(anchor) {
			continue
		}
		if score := share(want, wordsOf(sentence)); score >= nearbyShare && score > similarity {
			existing, similarity = sentence, score
		}
	}
	return existing, similarity
}

// sectionAround is the text from the last heading before at to the next one.
func sectionAround(body string, at int) string {
	start := 0
	for i := 0; i < len(body); {
		if body[i] == '#' {
			if i >= at {
				return body[start:i]
			}
			start = i
		}
		nl := strings.IndexByte(body[i:], '\n')
		if nl < 0 {
			break
		}
		i += nl + 1
	}
	return body[start:]
}

// addHit adds h. Of two hits on one page the graver stays.
func addHit(hits []Hit, h Hit) []Hit {
	grave := []Relation{Similar, Same, Conflict}
	i := slices.IndexFunc(hits, func(have Hit) bool { return have.Path == h.Path })
	if i < 0 {
		return append(hits, h)
	}
	if slices.Index(grave, h.Relation) > slices.Index(grave, hits[i].Relation) {
		hits[i] = h
	}
	return hits
}

type words map[string]bool

// relation is Conflict when the two say the same but for a "not", or for a figure that
// each has and the other has not; otherwise Similar.
func relation(want, have words) Relation {
	if want.any(isNegation) != have.any(isNegation) {
		w, h := want.without(isNegation), have.without(isNegation)
		if share(w, h) >= subjectShare && share(h, w) >= subjectShare {
			return Conflict
		}
		return Similar
	}
	hasFigure := func(word string) bool { return len(figuresOf(word)) > 0 }
	wf, hf := want.figures(), have.figures()
	if share(wf, hf) < 1 && share(hf, wf) < 1 && len(wf) > 0 && len(hf) > 0 &&
		share(want.without(hasFigure), have.without(hasFigure)) >= subjectShare {
		return Conflict
	}
	return Similar
}

func (w words) any(is func(string) bool) bool {
	for word := range w {
		if is(word) {
			return true
		}
	}
	return false
}

func (w words) without(is func(string) bool) words {
	out := words{}
	for word := range w {
		if !is(word) {
			out[word] = true
		}
	}
	return out
}

func (w words) figures() words {
	out := words{}
	for word := range w {
		for _, f := range figuresOf(word) {
			out[f] = true
		}
	}
	return out
}

var negations = strings.Fields("cannot neither never no none nor not without")

func isNegation(word string) bool {
	word = strings.ReplaceAll(word, "’", "'")
	return slices.Contains(negations, word) || strings.HasSuffix(word, "n't")
}

var numberWords = map[string]string{
	"two": "2", "three": "3", "four": "4", "five": "5", "six": "6", "seven": "7",
	"eight": "8", "nine": "9", "ten": "10", "eleven": "11", "twelve": "12",
}

var figureRE = regexp.MustCompile(`\d+(?:[.,]\d+)*`)

// figuresOf are the numbers in a word. The digits of an address are none.
func figuresOf(word string) []string {
	if digits, ok := numberWords[word]; ok {
		return []string{digits}
	}
	if strings.Contains(word, "://") || strings.ContainsAny(word, "(=<>") {
		return nil
	}
	out := figureRE.FindAllString(word, -1)
	for i := range out {
		out[i] = strings.ReplaceAll(out[i], ",", "")
	}
	return out
}

var stopWords = strings.Fields(`a an and are as at be been being by can do does for from get gets had has
	have in into is it its may of on or should so than that the their then there these they this to was
	were which will with would`)

var listNumberRE = regexp.MustCompile(`(?m)^\s*(?:#{1,6}\s+)?[*_]*\d{1,9}[.)]\s+`)

// wordsOf are the words of a statement that say something, without the number of a
// list item, which is not a figure.
func wordsOf(s string) words {
	out := words{}
	for word := range strings.FieldsSeq(normalize(listNumberRE.ReplaceAllString(s, ""))) {
		word = strings.Trim(word, ".,;:!?()[]{}\"'`*_#")
		// "10+ days" and "10 days" name one figure; "C++" stays.
		if t := strings.TrimRight(word, "+"); t != "" && !strings.ContainsFunc(t, func(r rune) bool {
			return !unicode.IsDigit(r) && !strings.ContainsRune(".,%$", r)
		}) {
			word = t
		}
		if word != "" && !slices.Contains(stopWords, word) {
			out[word] = true
		}
	}
	return out
}

// share is how much of want is in have, 0 for no want.
func share(want, have words) float64 {
	if len(want) == 0 {
		return 0
	}
	n := 0
	for word := range want {
		if have[word] {
			n++
		}
	}
	return float64(n) / float64(len(want))
}
