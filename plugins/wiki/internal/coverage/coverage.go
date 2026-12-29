// Package coverage decides whether a wiki already states every fact of a question and
// its answer, as pure functions around a language model.
//
// The answers a company has given to others hold facts nobody wrote down elsewhere.
// Before such an answer is thrown away, each of its facts has to be in the wiki. A model
// can compare facts whatever their wording, but it also says "covered" of what it only
// half read, and a wrong "covered" loses a fact for good. So it has to quote the wiki
// for every fact, character for character: a quote that no passage has counts for
// nothing, and the verdict is worked out here from the facts, whatever the model says it
// is. What was not found is searched for a second time by its own words, because a
// fact that is mentioned in passing is not among the passages the question brings up.
package coverage

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"example.com/omni/plugin/ask"
)

// Passage is a piece of a page.
type Passage struct {
	Path    string `json:"path"`
	Link    string `json:"link"`
	Section string `json:"section"` // the page's title, and the heading
	// Keyword: it was found by the words of a fact and not by the search.
	Keyword bool   `json:"keyword,omitempty"`
	Text    string `json:"-"`
}

// Finder finds passages.
type Finder interface {
	// Search finds the k passages closest in meaning to text, best first.
	Search(ctx context.Context, text string, k int) ([]Passage, error)
	// Words finds passages that have the rarer words of a fact.
	Words(fact string) []Passage
}

// Verdict is what the wiki has of an answer.
type Verdict string

const (
	// Covered: every fact that can be checked is stated.
	Covered Verdict = "covered"
	// Partial: some are not.
	Partial Verdict = "partial"
	// Contradicts: the wiki says something else about one, whatever it says about the
	// others.
	Contradicts Verdict = "contradicts"
	// Missing: there is nothing on the subject.
	Missing Verdict = "missing"
)

// Status is how the wiki treats one claim.
type Status string

const (
	Supported    Status = "supported"
	Absent       Status = "missing"
	Contradicted Status = "contradicted"
	// The others are not held against the wiki.
	Fluff    Status = "fluff"    // nothing in it can be checked
	Future   Status = "future"   // a plan or an offer, not what is
	Nitpick  Status = "nitpick"  // a supported claim said again
	Specific Status = "customer" // one named customer's own arrangements
)

func (s Status) skipped() bool {
	return s == Fluff || s == Future || s == Nitpick || s == Specific
}

// Claim is one fact of the answer.
type Claim struct {
	Claim  string `json:"claim"`
	Status Status `json:"status"`
	// Quote is the wiki's own words, for one that is supported or contradicted, from
	// the passage Source (from 1).
	Quote  string `json:"quote,omitempty"`
	Source int    `json:"source,omitempty"`
	// Missing is a sentence that could be added to a page as it is.
	Missing string `json:"missing_fact,omitempty"`
	// Recheck is what the second search made of it: stated, partly, absent,
	// contradicted, or unverified for a quote no passage has. Lacks is the detail that
	// a partly stated one lacks.
	Recheck string `json:"recheck,omitempty"`
	Lacks   string `json:"lacks,omitempty"`
}

// Skipped is a claim that was not held against the wiki.
type Skipped struct {
	Fact   string `json:"fact"`
	Reason Status `json:"reason"`
}

// Quote is a place in the wiki, for or against a claim.
type Quote struct {
	Claim   string `json:"claim"`
	Quote   string `json:"quote"`
	Path    string `json:"path"`
	Link    string `json:"link"`
	Section string `json:"section"`
}

// Recheck says what the second search did.
type Recheck struct {
	Facts        int `json:"facts"`
	Stated       int `json:"stated"`
	Contradicted int `json:"contradicted"`
	// Left were not searched for, being over the limit.
	Left int `json:"left,omitempty"`
	// Error: it failed, and the first verdict stands.
	Error string `json:"error,omitempty"`
}

// Result is the answer of Check.
type Result struct {
	Verdict        Verdict   `json:"verdict"`
	MissingFacts   []string  `json:"missing_facts"`
	Contradictions []Quote   `json:"contradictions"`
	Evidence       []Quote   `json:"evidence"`
	SkippedFacts   []Skipped `json:"skipped_facts"`
	// Rationale is the model's, with a note in brackets for what was decided against
	// it.
	Rationale string    `json:"rationale"`
	Claims    []Claim   `json:"claims"`
	Recheck   *Recheck  `json:"recheck,omitempty"`
	Passages  []Passage `json:"passages"`
}

// Limits.
const (
	// MaxQuestion and MaxAnswer are what can be checked, in characters.
	MaxQuestion, MaxAnswer = 4000, 12000
	// DefaultPassages and MaxPassages are how many passages the model judges by.
	DefaultPassages, MaxPassages = 6, 10
	// maxFacts is how many facts are searched for again, each for factPassages.
	maxFacts, factPassages = 8, 4
	// maxPassage is how much of a passage the model reads, in characters.
	maxPassage = 6000
	// queryAnswer is how much of the answer the search text has beside the question.
	// More would be past what embedding models read.
	queryAnswer = 600
	// minQuote is how many words a quote needs to state something: a title names a
	// subject and says nothing of it.
	minQuote = 4
)

// Check judges answer to question by k passages (0 is DefaultPassages). recheck
// searches again for each fact that is missing.
//
// **Requires:** question and answer are not blank and within the limits.
// **Ensures:** every quote stands in the passage it is of. Covered has a quote for each
// claim that is not skipped.
// **On a search or a model that fails:** its error; in the second search, the first
// verdict with Recheck.Error.
func Check(ctx context.Context, m ask.Model, f Finder, question, answer string, k int, recheck bool) (Result, error) {
	if k <= 0 {
		k = DefaultPassages
	}
	passages, err := f.Search(ctx, searchText(question, answer), min(k, MaxPassages))
	if err != nil {
		return Result{}, err
	}
	var a judged
	if err := ask.JSON(ctx, m, judgePrompt(question, answer, passages), &a); err != nil {
		return Result{}, err
	}
	r := verdictOf(a, passages)
	if recheck {
		r = again(ctx, m, f, question, r)
	}
	return r, nil
}

func searchText(question, answer string) string {
	var parts []string
	for _, line := range strings.Split(answer, "\n") {
		if line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "-*•")); line != "" {
			parts = append(parts, line)
		}
	}
	flat := strings.Join(parts, " ")
	if r := []rune(flat); len(r) > queryAnswer {
		flat = string(r[:queryAnswer])
		if i := strings.LastIndexByte(flat, ' '); i > 0 {
			flat = flat[:i]
		}
	}
	return strings.TrimSpace(strings.TrimSpace(question) + " " + flat)
}

// judged is the model's answer to judgePrompt.
type judged struct {
	Claims []struct {
		Claim   string `json:"claim"`
		Status  Status `json:"status"`
		Source  int    `json:"source"`
		Quote   string `json:"quote"`
		Missing string `json:"missingFact"`
	} `json:"claims"`
	Verdict   Verdict `json:"verdict"`
	Rationale string  `json:"rationale"`
}

// verdictOf checks what the model said and works out the verdict.
func verdictOf(a judged, passages []Passage) Result {
	quotes := newQuotes(passages)
	var claims []Claim
	unquoted, supported := 0, 0
	for _, c := range a.Claims {
		out := Claim{Claim: strings.TrimSpace(c.Claim), Status: Status(strings.ToLower(strings.TrimSpace(string(c.Status))))}
		if out.Claim == "" {
			continue
		}
		switch {
		case out.Status.skipped():
		case out.Status == Supported || out.Status == Contradicted:
			if at := quotes.find(c.Quote, c.Source); at > 0 {
				out.Quote, out.Source = strings.TrimSpace(c.Quote), at
			} else {
				unquoted++
				out.Status = Absent
			}
		default:
			out.Status = Absent // an unknown one never counts as support
		}
		if out.Status == Supported {
			supported++
		}
		if out.Status == Absent {
			if out.Missing = strings.TrimSpace(c.Missing); out.Missing == "" {
				out.Missing = out.Claim
			}
		}
		claims = append(claims, out)
	}
	notes := []string{strings.TrimSpace(a.Rationale)}
	if unquoted > 0 {
		notes = append(notes, fmt.Sprintf("[%d of the quotes stand in no passage, so those facts are listed as missing.]", unquoted))
	}
	if supported == 0 {
		// There is nothing for a nitpick to say again.
		for i := range claims {
			if claims[i].Status == Nitpick {
				claims[i].Status, claims[i].Missing = Absent, claims[i].Claim
			}
		}
	}
	r := resultOf(claims, passages)
	if len(claims) == 0 {
		r.Verdict = Partial
		notes = append(notes, "[The model listed no facts, so nothing was checked.]")
	}
	if said := Verdict(strings.ToLower(strings.TrimSpace(string(a.Verdict)))); said != r.Verdict {
		notes = append(notes, fmt.Sprintf("[The model said %q; the facts make it %q.]", said, r.Verdict))
	}
	r.Rationale = strings.TrimSpace(strings.Join(notes, " "))
	return r
}

// resultOf is the result claims come to.
//
// **Requires:** a supported or contradicted claim has its quote and passage.
func resultOf(claims []Claim, passages []Passage) Result {
	r := Result{
		MissingFacts: []string{}, Contradictions: []Quote{}, Evidence: []Quote{}, SkippedFacts: []Skipped{},
		Claims: append([]Claim{}, claims...), Passages: append([]Passage{}, passages...),
	}
	for _, c := range claims {
		switch {
		case c.Status.skipped():
			r.SkippedFacts = append(r.SkippedFacts, Skipped{c.Claim, c.Status})
		case c.Status == Absent:
			r.MissingFacts = append(r.MissingFacts, c.Missing)
		default:
			p := passages[c.Source-1]
			q := Quote{c.Claim, c.Quote, p.Path, p.Link, p.Section}
			if c.Status == Contradicted {
				r.Contradictions = append(r.Contradictions, q)
			} else {
				r.Evidence = append(r.Evidence, q)
			}
		}
	}
	switch {
	case len(r.Contradictions) > 0:
		r.Verdict = Contradicts
	case len(r.MissingFacts) == 0:
		r.Verdict = Covered
	case len(r.Evidence) > 0:
		r.Verdict = Partial
	default:
		r.Verdict = Missing
	}
	return r
}

// again searches for the missing facts of r one by one and asks the model about what
// that brings up, in one question.
func again(ctx context.Context, m ask.Model, f Finder, question string, r Result) Result {
	var facts []int // of r.Claims
	for i, c := range r.Claims {
		if c.Status == Absent {
			facts = append(facts, i)
		}
	}
	if len(facts) == 0 {
		return r
	}
	did := Recheck{Left: max(0, len(facts)-maxFacts)}
	facts = facts[:min(len(facts), maxFacts)]
	did.Facts = len(facts)

	passages := slices.Clone(r.Passages)
	found := make([][]int, len(facts)) // passages from 1
	for n, i := range facts {
		more, err := f.Search(ctx, r.Claims[i].Missing, factPassages)
		if err != nil {
			did.Error = err.Error()
			r.Recheck = &did
			return r
		}
		for _, p := range append(more, f.Words(r.Claims[i].Missing)...) {
			at := slices.IndexFunc(passages, func(q Passage) bool {
				return q.Path == p.Path && (q.Text == p.Text || q.Section == p.Section && strings.Contains(q.Text, p.Text))
			})
			if at < 0 {
				at = len(passages)
				passages = append(passages, p)
			}
			if !slices.Contains(found[n], at+1) {
				found[n] = append(found[n], at+1)
			}
		}
	}
	if slices.ContainsFunc(found, func(at []int) bool { return len(at) > 0 }) {
		var a rechecked
		if err := ask.JSON(ctx, m, recheckPrompt(question, r.Claims, facts, found, passages), &a); err != nil {
			did.Error = err.Error()
			r.Recheck = &did
			return r
		}
		return merge(r, a, facts, passages, did)
	}
	return merge(r, rechecked{}, facts, passages, did)
}

// rechecked is the model's answer to recheckPrompt.
type rechecked struct {
	Facts []struct {
		ID      int    `json:"id"`
		Status  string `json:"status"`
		Source  int    `json:"source"`
		Quote   string `json:"quote"`
		Missing string `json:"missing"`
	} `json:"facts"`
}

// merge is r with what the second look found.
func merge(r Result, a rechecked, facts []int, passages []Passage, did Recheck) Result {
	quotes := newQuotes(passages)
	claims := slices.Clone(r.Claims)
	for _, f := range a.Facts {
		if f.ID < 1 || f.ID > len(facts) || claims[facts[f.ID-1]].Recheck != "" {
			continue
		}
		c := &claims[facts[f.ID-1]]
		c.Recheck = strings.ToLower(strings.TrimSpace(f.Status))
		switch c.Recheck {
		case "partly":
			c.Lacks = strings.TrimSpace(f.Missing)
		case "stated", "contradicted":
			quote := strings.TrimSpace(f.Quote)
			at := quotes.find(quote, f.Source)
			if at == 0 || strings.HasPrefix(quote, "#") || len(strings.Fields(quote)) < minQuote {
				c.Recheck = "unverified"
				continue
			}
			c.Quote, c.Source, c.Missing = quote, at, ""
			if c.Status = Contradicted; f.Status == "stated" {
				c.Status = Supported
				did.Stated++
			} else {
				did.Contradicted++
			}
		case "absent":
		default:
			c.Recheck = "unverified"
		}
	}
	out := resultOf(claims, passages)
	out.Rationale, out.Recheck = r.Rationale, &did
	if out.Verdict != r.Verdict {
		out.Rationale = strings.TrimSpace(fmt.Sprintf("%s [A second search, for each missing fact, made %q of %q.]", out.Rationale, out.Verdict, r.Verdict))
	}
	return out
}

// quotes finds quotes in passages.
type quotes []string

func newQuotes(passages []Passage) quotes {
	out := make(quotes, len(passages))
	for i, p := range passages {
		out[i] = plain(p.Text)
	}
	return out
}

// find is the passage, from 1, that has quote: cited if it does, else the first; 0 for
// none.
func (q quotes) find(quote string, cited int) int {
	quote = plain(quote)
	if quote == "" {
		return 0
	}
	if cited >= 1 && cited <= len(q) && strings.Contains(q[cited-1], quote) {
		return cited
	}
	return slices.IndexFunc(q, func(text string) bool { return strings.Contains(text, quote) }) + 1
}

var (
	linkRE = regexp.MustCompile(`!?\[([^\]]*)\]\([^)\s]*(?:\s+"[^"]*")?\)`)
	marks  = strings.NewReplacer("‘", "'", "’", "'", "“", `"`, "”", `"`, "–", "-", "—", "-", "\u00a0", " ",
		"**", "", "__", "", "`", "", "*", "")
)

// plain is s as it reads, so that a quote without the marks of markdown is found. No
// word is dropped or moved.
func plain(s string) string {
	return strings.Join(strings.Fields(marks.Replace(strings.ToLower(linkRE.ReplaceAllString(s, "$1")))), " ")
}

// clip is s of at most limit characters.
func clip(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit]) + "…"
}

// Valid says what is wrong with a question and answer, nil for nothing.
func Valid(question, answer string) error {
	switch {
	case strings.TrimSpace(question) == "" || strings.TrimSpace(answer) == "":
		return errors.New("question and answer are required")
	case utf8.RuneCountInString(question) > MaxQuestion:
		return fmt.Errorf("the question is too long (at most %d characters)", MaxQuestion)
	case utf8.RuneCountInString(answer) > MaxAnswer:
		return fmt.Errorf("the answer is too long (at most %d characters): check it in parts", MaxAnswer)
	}
	return nil
}
