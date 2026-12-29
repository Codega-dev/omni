// Package addition puts one new fact on the right page of a wiki, as pure functions
// around a language model.
//
// Which page is the easy part. The hard one is that a model that is handed a page to
// add a sentence to also straightens a list, rounds a figure or drops a sentence it
// thinks is said twice, and nobody who reads the change can tell that from what was
// asked for. So the model never writes a page. It names an anchor, lines it has to copy
// from the page, and the text that follows them ("insert") or takes their place
// ("replace"). The anchor is looked up in the page when the plan is made and again when
// it is carried out, so nothing outside it can change.
//
// The other guard is against saying a thing twice: what the pages already say on the
// matter is reported with every plan, and a person decides.
package addition

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"example.com/omni/plugin/ask"
)

// Page is a page the text could go on.
type Page struct {
	Path, Title, Link string
	// Body is its text without the front matter, which nothing here changes.
	Body string
	// Score is how well the search liked it.
	Score float64
}

// Operation says what a plan does with its anchor.
type Operation string

const (
	Insert  Operation = "insert"
	Replace Operation = "replace"
)

// Limits.
const (
	// MaxSource is how many characters of a longer text Extract and Request.Source take.
	MaxSource = 20000
	// maxPage is how much of one page the model reads, in bytes. The start of a page
	// has its headings, which is enough to judge whether the text belongs there.
	maxPage = 24000
	// maxSiblings and maxSibling bound what the model is told of the other claims.
	maxSiblings, maxSibling = maxClaims, 1000
	// maxOther is how many places a plan offers beside its own.
	maxOther = 2
	// tries is how often the model is asked for a plan. An anchor that was not copied
	// is usually right the second time, when the model is told; a third try has not
	// been worth the wait.
	tries = 2
)

// Answer is a question a person has decided.
type Answer struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// Request is a text and where it may go.
type Request struct {
	Text string
	// Pages are what the model chooses from, at least one.
	Pages []Page
	// Chosen: a person chose the one page there is, so the model may not decline it.
	Chosen bool
	// Also are pages to check for what they already say, beside Pages.
	Also []Page
	// Source is the longer text that Text is a claim of, and Siblings the other claims
	// of it. The model reads them to understand Text; nothing of them may be added.
	Source   string
	Siblings []string
	Answered []Answer
}

// Plan is a proposed change. Nothing has been written.
type Plan struct {
	// NoGoodHome: none of the pages is a place for the text; Message says why. Only
	// Duplicates is set beside it.
	NoGoodHome bool
	Message    string

	Page      *Page // one of Request.Pages
	Operation Operation
	// Anchor is the page's own text.
	Anchor string
	// New is what follows Anchor, or takes its place. It is "" when the page says it
	// all already: an answer, not a failure.
	New       string
	Rationale string
	// Other are more anchors on the page that the new text could follow.
	Other      []string
	Duplicates []Hit
}

// reply is what the model answers.
type reply struct {
	Path                string    `json:"path"`
	Operation           Operation `json:"operation"`
	AnchorText          string    `json:"anchorText"`
	OtherAnchors        []string  `json:"otherAnchors"`
	Insertion           string    `json:"insertion"`
	Replacement         string    `json:"replacement"`
	Rationale           string    `json:"rationale"`
	AlreadyPresent      bool      `json:"alreadyPresent"`
	AlreadyPresentQuote string    `json:"alreadyPresentQuote"`
	Conflicts           bool      `json:"conflicts"`
	ConflictQuote       string    `json:"conflictQuote"`
	NoGoodHome          bool      `json:"noGoodHome"`
	NoGoodHomeReason    string    `json:"noGoodHomeReason"`
}

// rejected is an answer that cannot be used. why is for the model, which is asked again.
type rejected struct{ why string }

func (e *rejected) Error() string { return e.why }

// Place asks the model where r.Text goes.
//
// **Ensures:** the plan's anchor, and each of Other, is text that stands in its page
// once, in whole lines, where text can follow; a replace rewrites at most
// maxReplaceLines lines. Every duplicate but one the model reworded quotes its page.
// **On a model that fails:** its error, at once. **On no usable answer in tries tries:**
// an error that says what was wrong with the last.
func Place(ctx context.Context, m ask.Model, r Request) (Plan, error) {
	if strings.TrimSpace(r.Text) == "" || len(r.Pages) == 0 {
		return Plan{}, errors.New("a text and a page to put it on are required")
	}
	// The search for repeats needs no model, and looks at the text alone.
	scanned := append(slices.Clone(r.Pages), r.Also...)
	hits := Existing(r.Text, scanned)
	note := ""
	for try := 1; ; try++ {
		raw, err := m.Ask(ctx, placePrompt(r, note))
		if err != nil {
			return Plan{}, err
		}
		p, err := readPlan(raw, r, scanned, hits)
		if err == nil && !(p.NoGoodHome && r.Chosen && try < tries) {
			return p, nil
		}
		note = `a person chose this page, so "noGoodHome" is not an available answer: find the best position on it, give the new material a heading if it needs one, and put other possible positions in "otherAnchors" if the position is unclear`
		if err != nil {
			note = err.Error()
			if try == tries {
				return Plan{}, fmt.Errorf("the model found no usable place for the text: %w", err)
			}
		}
	}
}

func readPlan(raw string, r Request, scanned []Page, hits []Hit) (Plan, error) {
	var a reply
	if err := ask.Decode(raw, &a); err != nil {
		return Plan{}, &rejected{err.Error()}
	}
	hits = slices.Clone(hits)
	if quote := strings.TrimSpace(a.ConflictQuote); a.Conflicts && quote != "" {
		// A conflict is shown as what a page says, so a quote on no page is dropped.
		if h, ok := quoted(scanned, quote); ok {
			h.Relation = Conflict
			hits = addHit(hits, h)
		}
	}
	if a.NoGoodHome {
		why := strings.TrimSpace(a.NoGoodHomeReason)
		if why == "" {
			why = "None of the closest pages is a reasonable home for this text."
		}
		return Plan{NoGoodHome: true, Message: why, Duplicates: hits}, nil
	}
	i := slices.IndexFunc(r.Pages, func(p Page) bool { return p.Path == a.Path })
	if i < 0 {
		return Plan{}, &rejected{fmt.Sprintf("you named the page %q, which is not in the candidate list", a.Path)}
	}
	page := &r.Pages[i]
	op, text := a.Operation, strings.TrimSpace(a.Insertion)
	switch op {
	case "", Insert:
		op = Insert
	case Replace:
		text = strings.TrimSpace(a.Replacement)
		if a.AlreadyPresent && (text == "" || text == strings.TrimSpace(a.AnchorText)) {
			op, text = Insert, "" // nothing to change: the page says it
		}
	default:
		return Plan{}, &rejected{fmt.Sprintf(`operation %q is not allowed; use "insert" or "replace"`, op)}
	}
	if text == "" && !a.AlreadyPresent {
		return Plan{}, &rejected{"there is nothing to insert"}
	}
	anchor, at, err := findAnchor(page.Body, a.AnchorText, op, text)
	if err != nil {
		return Plan{}, err
	}
	p := Plan{Page: page, Operation: op, Anchor: anchor, New: text, Rationale: strings.TrimSpace(a.Rationale)}
	if op == Insert && text != "" {
		p.Other = otherAnchors(page.Body, a.OtherAnchors, anchor, text)
	}
	if existing, score := nearby(page.Body, at, anchor, text); existing != "" {
		hits = addHit(hits, hitOn(page, existing, score, relation(wordsOf(text), wordsOf(existing))))
	}
	if quote := strings.TrimSpace(a.AlreadyPresentQuote); a.AlreadyPresent && quote != "" {
		h, ok := quoted(scanned, quote)
		if !ok {
			h = hitOn(page, quote, 1, Same)
		}
		h.Similarity, h.Relation = 1, Same
		hits = addHit(hits, h)
	}
	p.Duplicates = hits
	return p, nil
}

// findAnchor is verifyAnchor with what op asks for beside it.
func findAnchor(body, proposed string, op Operation, text string) (anchor string, at int, err error) {
	if anchor, at, err = verifyAnchor(body, proposed); err != nil {
		return "", 0, err
	}
	if op == Replace {
		return anchor, at, checkReplace(anchor, proposed, text)
	}
	return fitAnchor(body, anchor, at, text)
}

// otherAnchors are the proposed ones that pass what the plan's own had to, less the
// plan's own and repeats. One that fails is only one place less to offer.
func otherAnchors(body string, proposed []string, chosen, text string) []string {
	var out []string
	for _, p := range proposed {
		anchor, _, err := findAnchor(body, p, Insert, text)
		if err == nil && anchor != chosen && !slices.Contains(out, anchor) && len(out) < maxOther {
			out = append(out, anchor)
		}
	}
	return out
}

// quoted is the first page that has quote, as a hit without a relation.
func quoted(pages []Page, quote string) (Hit, bool) {
	for i := range pages {
		if span, _, ok := FindSpan(pages[i].Body, quote); ok {
			return hitOn(&pages[i], span, 0, Similar), true
		}
	}
	return Hit{}, false
}

func placePrompt(r Request, note string) string {
	var b strings.Builder
	text := strings.TrimSpace(r.Text)
	b.WriteString(placeIntro + text + "\n\"\"\"\n")
	if source := strings.TrimSpace(r.Source); source != "" {
		b.WriteString("\nSource message the information was extracted from (CONTEXT ONLY, NOT A SOURCE OF FACTS):\n\"\"\"\n")
		b.WriteString(clip(source, MaxSource) + sourceRules)
	}
	var siblings []string
	for _, s := range r.Siblings {
		if s = strings.TrimSpace(s); s != "" && s != text && len(siblings) < maxSiblings {
			siblings = append(siblings, "- "+clip(s, maxSibling)+"\n")
		}
	}
	if len(siblings) > 0 {
		b.WriteString("\nOther claims from the same source, each planned separately (CONTEXT ONLY, NOT PART OF THIS EDIT):\n")
		b.WriteString(strings.Join(siblings, "") + siblingRules)
	}
	if len(r.Answered) > 0 {
		b.WriteString("\nAnswers already given (treat these as fact). Your plan must follow them, even where you would\nhave chosen something else: an answer decides the page, the position or the wording it is about.\n")
		for _, a := range r.Answered {
			fmt.Fprintf(&b, "- %s → %s\n", strings.TrimSpace(a.Question), strings.TrimSpace(a.Answer))
		}
	}
	b.WriteString("\nCandidate pages:\n")
	for _, p := range r.Pages {
		body := p.Body
		if len(body) > maxPage {
			at := maxPage
			for !utf8.RuneStart(body[at]) {
				at--
			}
			body = body[:at] + "\n…[truncated]"
		}
		fmt.Fprintf(&b, "\n--- BEGIN %s (title: %s) ---\n%s\n--- END %s ---\n", p.Path, p.Title, body, p.Path)
	}
	b.WriteString(placeRules)
	if r.Chosen {
		b.WriteString(chosenRules)
	}
	if note != "" {
		fmt.Fprintf(&b, "\n\nYour previous answer was rejected: %s\nFix exactly that. The anchor is checked against the page character by character, so copy\nit out of the text above rather than typing it, and make sure it occurs only once.", note)
	}
	return b.String()
}

// clip is s of at most limit characters, with a mark where it was cut.
func clip(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + "\n…[truncated]"
}

// Kind is what sort of statement a claim is.
type Kind string

// Claims of the kind Noise are greetings and the like, kept so that a person sees what
// was left out.
const Noise Kind = "noise"

var kinds = []Kind{"policy", "process", "fact", "announcement", Noise}

// maxClaims is more than anyone wants to go through at once.
const maxClaims = 12

// Claim is one statement of a longer text, worded to stand on its own.
type Claim struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	Kind Kind   `json:"kind"`
	// Quote is the passage it comes from, as the model gives it.
	Quote string `json:"source_quote"`
}

// Extract splits a message or notes into claims that can be placed one by one.
//
// **Requires:** text is at most MaxSource characters.
// **On an answer that cannot be read, or a claim of no known kind:** an error.
func Extract(ctx context.Context, m ask.Model, text string) ([]Claim, error) {
	var a struct {
		Claims []struct {
			Text  string `json:"text"`
			Kind  string `json:"kind"`
			Quote string `json:"sourceQuote"`
		} `json:"claims"`
	}
	if err := ask.JSON(ctx, m, extractIntro+strings.TrimSpace(text)+extractRules, &a); err != nil {
		return nil, err
	}
	out := []Claim{}
	for _, c := range a.Claims {
		text, kind := strings.TrimSpace(c.Text), Kind(strings.ToLower(strings.TrimSpace(c.Kind)))
		if text == "" || len(out) == maxClaims {
			continue
		}
		if !slices.Contains(kinds, kind) {
			return nil, fmt.Errorf("the model gave a claim the unknown kind %q", c.Kind)
		}
		out = append(out, Claim{ID: ID(text), Text: text, Kind: kind, Quote: strings.TrimSpace(c.Quote)})
	}
	return out, nil
}
