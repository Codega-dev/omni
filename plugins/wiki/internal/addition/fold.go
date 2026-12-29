package addition

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// Several changes to one page. Each becomes a suggestion of its own, but two changes to
// the same lines cannot: accepting one would leave the other without the text it is
// about. Two that change different words there, or that add at the same place, become
// one suggestion. Two that rewrite the same words are a choice only a person can make,
// so the later one is refused.

// Change is one plan to carry out on a page.
type Change struct {
	Operation Operation // "" is Insert
	Anchor    string    // as the plan had it; it is looked up again
	New       string
}

// Edit is what one or more changes do to a page: the bytes from From to To become Text.
type Edit struct {
	From, To int
	Text     string
	// Changes are the indexes of the changes it carries out, in order.
	Changes []int
}

// Collision is a change that was left out because it rewrites what With does.
type Collision struct{ Index, With int }

func (c Collision) Error() string {
	return fmt.Sprintf("addition %d rewrites the same words as addition %d: plan the two as one change, or apply this one after the draft is published", c.Index, c.With)
}

// piece is one change as the smallest span it rewrites; an insertion's is empty.
// Its lines are those a replace offers as one suggestion.
type piece struct {
	index    int
	from, to int
	text     string
	lineFrom int
	lineTo   int
}

// Fold works out the edits that carry out changes on body.
//
// **Ensures:** the edits are in the order of the page and do not touch; every change is
// in one edit or in collisions.
// **On a change that does not fit the page as it is now:** *Misfit, naming the first.
func Fold(body string, changes []Change) (edits []Edit, collisions []Collision, err error) {
	var pieces []piece
	for i, c := range changes {
		p, err := pieceOf(body, c)
		if err != nil {
			return nil, nil, &Misfit{Index: i, Err: err}
		}
		p.index = i
		if j := slices.IndexFunc(pieces, p.collides); j >= 0 {
			collisions = append(collisions, Collision{Index: i, With: pieces[j].index})
			continue
		}
		pieces = append(pieces, p)
	}
	slices.SortStableFunc(pieces, func(a, b piece) int {
		return cmp.Or(cmp.Compare(a.from, b.from), cmp.Compare(a.to, b.to),
			// At one place, a clause that ends the line goes before a new block.
			cmp.Compare(strings.Count(a.text[:min(1, len(a.text))], "\n"), strings.Count(b.text[:min(1, len(b.text))], "\n")))
	})
	var group []piece
	flush := func() {
		if len(group) == 0 {
			return
		}
		e := Edit{From: len(body)}
		for _, p := range group {
			e.From, e.To = min(e.From, p.lineFrom), max(e.To, p.lineTo)
			e.Changes = append(e.Changes, p.index)
		}
		var b strings.Builder
		at := e.From
		for _, p := range group {
			b.WriteString(body[at:p.from] + p.text)
			at = p.to
		}
		b.WriteString(body[at:e.To])
		e.Text = b.String()
		slices.Sort(e.Changes)
		edits, group = append(edits, e), nil
	}
	for _, p := range pieces {
		if !slices.ContainsFunc(group, p.touches) {
			flush()
		}
		group = append(group, p)
	}
	flush()
	return edits, collisions, nil
}

// Misfit is a change that cannot be made on the page as it is.
type Misfit struct {
	Index int
	Err   error
}

func (e *Misfit) Error() string { return e.Err.Error() }
func (e *Misfit) Unwrap() error { return e.Err }

func pieceOf(body string, c Change) (piece, error) {
	text := strings.TrimSpace(c.New)
	op := cmp.Or(c.Operation, Insert)
	if op != Insert && op != Replace {
		return piece{}, fmt.Errorf(`unknown operation %q: use "insert" or "replace"`, op)
	}
	if text == "" {
		return piece{}, errors.New("there is no text to add")
	}
	anchor, at, err := findAnchor(body, c.Anchor, op, text)
	if err != nil {
		return piece{}, err
	}
	if op == Insert {
		text = joined(anchor, text)
	}
	from, to, text := changed(anchor, text)
	p := piece{from: at + from, to: at + to, text: text, lineFrom: at, lineTo: at + len(anchor)}
	if from == to && strings.HasPrefix(text, "\n") {
		p.lineFrom, p.lineTo = p.from, p.to // new lines leave the anchor's alone
	}
	return p, nil
}

// collides reports whether two pieces rewrite the same words. Insertions never do, and
// one at an end of a rewrite does not.
func (p piece) collides(q piece) bool {
	switch {
	case p.from == p.to && q.from == q.to:
		return false
	case p.from == p.to:
		return q.from < p.from && p.from < q.to
	case q.from == q.to:
		return p.from < q.from && q.from < p.to
	}
	return p.from < q.to && q.from < p.to
}

// touches reports whether two pieces that do not collide must be one suggestion: both
// rewrite one line, or both add at one place.
func (p piece) touches(q piece) bool {
	if p.lineFrom == p.lineTo && q.lineFrom == q.lineTo {
		return p.lineFrom == q.lineFrom
	}
	return p.lineFrom < q.lineTo && q.lineFrom < p.lineTo
}

// changed is the smallest span of old, in whole words, that makes it into new, and what
// takes its place: "12" to "125" is another word, not a "5" more.
func changed(old, new string) (from, to int, text string) {
	inWord := func(s string, at int) bool { // at stands inside a word of s
		return at > 0 && at < len(s) && wordByte(s[at-1]) && wordByte(s[at])
	}
	n := 0
	for n < len(old) && n < len(new) && old[n] == new[n] {
		n++
	}
	for n > 0 && (inWord(old, n) || inWord(new, n)) {
		n--
	}
	m := 0
	for m < len(old)-n && m < len(new)-n && old[len(old)-1-m] == new[len(new)-1-m] {
		m++
	}
	for m > 0 && (inWord(old, len(old)-m) || inWord(new, len(new)-m)) {
		m--
	}
	return n, len(old) - m, new[n : len(new)-m]
}

func wordByte(c byte) bool {
	return c >= utf8.RuneSelf || c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// Apply is body with edits made.
//
// **Requires:** edits are Fold's.
func Apply(body string, edits []Edit) string {
	var b strings.Builder
	at := 0
	for _, e := range edits {
		b.WriteString(body[at:e.From] + e.Text)
		at = e.To
	}
	return b.String() + body[at:]
}
