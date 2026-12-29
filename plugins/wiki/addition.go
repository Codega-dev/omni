package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"example.com/omni-plugin-wiki/internal/addition"
	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
	"example.com/omni/plugin/ask"
	"github.com/ricochet2200/glimmer/editors"
)

// Adding one fact to the wiki: where it goes (wiki.plan_addition, which writes
// nothing), and a draft with the change as a suggestion for a person to accept
// (wiki.apply_addition). A longer text is first split into facts
// (wiki.extract_additions), whose plans can go into one draft (wiki.apply_additions).
// What a plan is and how it is checked is in internal/addition.

const wikiPlanAdditionDescription = `Work out where one fact or sentence belongs in the wiki. Give the text; path forces a page. Answers the page, anchor_text (lines copied from the page that the new text follows, or that it replaces), the insertion or replacement, other places on the page in placements, and what the wiki already says about it in duplicates. Writes nothing.
If already_in_wiki is true, tell the person instead of applying it. If a duplicate's relation is "conflict", the wiki says something else: show both. If no_good_home is true there is nothing to apply. Otherwise give the answer to wiki_apply_addition.`

const wikiPlanAdditionSchema = `{"type":"object","properties":{` +
	`"text":{"type":"string","description":"the fact or sentence to add, one statement"},` +
	`"path":{"type":"string","description":"put it on this page, by file path or link, instead of the one that fits best"},` +
	`"exclude_prefixes":{"type":"array","items":{"type":"string"},"description":"leave out pages whose path starts with one of these, e.g. archive/"},` +
	`"source_text":{"type":"string","description":"the message or notes the text comes from; read to understand it, never added"},` +
	`"sibling_claims":{"type":"array","items":{"type":"string"},"description":"other facts of the same source that are added separately"},` +
	`"answered_questions":{"type":"array","items":{"type":"object","properties":{"question":{"type":"string"},"answer":{"type":"string"}}},"description":"questions of an earlier plan with the person's answers"}}` +
	`,"required":["text"]}`

// additionFields are the fields of a plan that applying it takes.
const additionFields = `"path":{"type":"string","description":"the plan's path"},` +
	`"operation":{"type":"string","enum":["insert","replace"],"description":"the plan's operation; insert when left out"},` +
	`"anchor_text":{"type":"string","description":"the plan's anchor_text, or that of one of its placements, unchanged: it is looked up in the page, so made-up text is refused"},` +
	`"insertion":{"type":"string","description":"the plan's insertion, for an insert"},` +
	`"replacement":{"type":"string","description":"the plan's replacement, for a replace"},` +
	`"rationale":{"type":"string","description":"the plan's rationale; the reviewer reads it"},` +
	`"text":{"type":"string","description":"the text as it was asked for"},` +
	`"duplicates":{"type":"array","items":{"type":"object"},"description":"the plan's duplicates, so that a conflict is pointed out to the reviewer"},` +
	`"source_quote":{"type":"string","description":"the passage of the source the text comes from"},` +
	`"answered_questions":{"type":"array","items":{"type":"object","properties":{"question":{"type":"string"},"answer":{"type":"string"}}}}`

const wikiApplyAdditionDescription = `Make the change wiki_plan_addition planned, as a draft with one pending suggestion. Nothing is published: the page stays as it is until a person accepts the suggestion in the editor and publishes the draft. Copy path, operation, anchor_text, insertion or replacement, rationale and duplicates from the plan. Answers the draft, the page's link and a status: suggested, or edited when the place cannot show a suggestion (a table, code), where the draft's page has the change itself. For a new page or a whole rewrite use wiki_save_page.`

const wikiApplyAdditionSchema = `{"type":"object","properties":{` + additionFields +
	`,"draft_name":{"type":"string","description":"a name for the draft"}}` +
	`,"required":["path","anchor_text"]}`

const wikiExtractAdditionsDescription = `Split a message, notes or a meeting summary into single facts that each make sense alone, to add them to the wiki one by one with wiki_plan_addition. Answers each with its kind (policy, process, fact, announcement, or noise for what is not worth adding) and the passage it comes from. Read-only.`

const wikiExtractAdditionsSchema = `{"type":"object","properties":{` +
	`"text":{"type":"string","description":"the text, at most 20000 characters"}}` +
	`,"required":["text"]}`

const wikiApplyAdditionsDescription = `Make several planned changes in one draft, each as a pending suggestion, as wiki_apply_addition does with one. Changes to the same place become one suggestion (merged); of two that rewrite the same words the later is left out (rejected).`

const wikiApplyAdditionsSchema = `{"type":"object","properties":{` +
	`"additions":{"type":"array","maxItems":20,"items":{"type":"object","properties":{` + additionFields + `},"required":["path","anchor_text"]}},` +
	`"draft_name":{"type":"string","description":"a name for the draft"}}` +
	`,"required":["additions"]}`

const (
	// planPages is how many pages the model reads to place a text, and planByWord how
	// many more are found by the names in it.
	planPages, planByWord = 5, 2
	// planHits is how many search results the pages are taken from. With some left
	// out more are asked for, as there is no way to tell the search.
	planHits, planHitsExcluding = 12, 20
	// maxAdditionText is what one fact may be long, in characters.
	maxAdditionText = 4000
	maxAdditions    = 20
	// answerSkip and answerAdd are what a person can say to a repeat.
	answerAdd, answerSkip = "Add anyway", "Skip this claim"
)

// planRequest is wiki.plan_addition's input.
type planRequest struct {
	Text            string            `json:"text"`
	Path            string            `json:"path"`
	ExcludePrefixes []string          `json:"exclude_prefixes"`
	SourceText      string            `json:"source_text"`
	SiblingClaims   []string          `json:"sibling_claims"`
	Answered        []addition.Answer `json:"answered_questions"`
}

// placement is a place on the page the new text could follow.
type placement struct {
	AnchorText string `json:"anchor_text"`
}

// planCandidate is a page the text could have gone on.
type planCandidate struct {
	Path  string  `json:"path"`
	Title string  `json:"title"`
	Link  string  `json:"link"`
	Score float64 `json:"score,omitempty"`
}

// planQuestion is something only a person can decide before the plan is applied.
type planQuestion struct {
	Question    string   `json:"question"`
	Kind        string   `json:"kind"` // "duplicate"
	Why         string   `json:"why_it_matters"`
	Options     []string `json:"options"`
	Recommended string   `json:"recommended"`
}

// plan is wiki.plan_addition's answer.
type plan struct {
	Text string `json:"text"`
	// NoGoodHome: there is no page for it, for the reason in Message.
	NoGoodHome bool   `json:"no_good_home"`
	Message    string `json:"message,omitempty"`

	Path        string             `json:"path,omitempty"`
	Title       string             `json:"title,omitempty"`
	Link        string             `json:"link,omitempty"`
	Operation   addition.Operation `json:"operation,omitempty"`
	AnchorText  string             `json:"anchor_text,omitempty"`
	Insertion   string             `json:"insertion,omitempty"`
	Replacement string             `json:"replacement,omitempty"`
	Rationale   string             `json:"rationale,omitempty"`
	// Placements are the places an insert can go, AnchorText's first.
	Placements []placement `json:"placements,omitempty"`
	// AlreadyInWiki: a page says it, in ExistingText.
	AlreadyInWiki bool            `json:"already_in_wiki"`
	ExistingText  string          `json:"existing_text,omitempty"`
	Duplicates    []addition.Hit  `json:"duplicates,omitempty"`
	Alternatives  []planCandidate `json:"alternatives,omitempty"`
	Questions     []planQuestion  `json:"questions,omitempty"`
}

func (s *server) planAdditionTool(ctx context.Context, body []byte) ([]byte, error) {
	var req planRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	p, err := s.planAddition(ctx, req)
	if err != nil {
		return nil, err
	}
	return json.Marshal(p)
}

// planAddition is wiki.plan_addition.
//
// **Ensures:** nothing is written. The anchor of the plan stands in the page as it is
// served; what the pages looked at already say is in Duplicates.
// **On a path that is no page:** NOT_FOUND. **On no model, or one that finds no place in
// two tries:** an error.
func (s *server) planAddition(ctx context.Context, req planRequest) (plan, error) {
	text := strings.TrimSpace(req.Text)
	if text == "" {
		return plan{}, errors.New("wiki: text is required")
	}
	if utf8.RuneCountInString(text) > maxAdditionText {
		return plan{}, fmt.Errorf("wiki: the text is too long to be one fact (at most %d characters): split it with wiki_extract_additions, or make a page of it with wiki_save_page", maxAdditionText)
	}
	excluded := excluding(req.ExcludePrefixes)
	model, ctx, err := s.modelFor(ctx)
	if err != nil {
		return plan{}, err
	}
	if !s.isLoaded() {
		return plan{}, s.waitingErr()
	}
	place := addition.Request{Text: text, Source: req.SourceText, Siblings: req.SiblingClaims, Answered: req.Answered}
	if strings.TrimSpace(req.Path) != "" {
		file, err := s.pageFile(ctx, "", req.Path)
		if err != nil {
			return plan{}, err
		}
		if excluded(file) {
			return plan{}, fmt.Errorf("wiki: the page %s is under an excluded prefix", file)
		}
		place.Pages, place.Chosen = []addition.Page{s.additionPage(s.servedPage(file), 0)}, true
	}
	found, err := s.pagesFor(ctx, text, len(req.ExcludePrefixes) > 0, func(p *wikitree.Page) bool {
		return excluded(p.Path) || (place.Chosen && p.Path == place.Pages[0].Path)
	}, !place.Chosen)
	switch {
	case err != nil && !place.Chosen:
		return plan{}, err
	case err != nil:
		log.Printf("wiki: plan an addition: other pages: %v", err) // only less is checked
	case place.Chosen:
		place.Also = found
	default:
		place.Pages = found
	}
	if len(place.Pages) == 0 {
		return plan{Text: text, NoGoodHome: true, Message: "No page of the wiki looks like a home for this text."}, nil
	}
	got, err := addition.Place(ctx, model, place)
	if err != nil {
		return plan{}, wikiErr(err)
	}

	out := plan{Text: text, NoGoodHome: got.NoGoodHome, Message: got.Message, Duplicates: got.Duplicates}
	if got.Page != nil {
		out.Path, out.Title, out.Link = got.Page.Path, got.Page.Title, got.Page.Link
		out.Operation, out.AnchorText, out.Rationale = got.Operation, got.Anchor, got.Rationale
		if got.Operation == addition.Replace {
			out.Replacement = got.New
		} else if out.Insertion = got.New; got.New != "" {
			for _, anchor := range append([]string{got.Anchor}, got.Other...) {
				out.Placements = append(out.Placements, placement{anchor})
			}
		}
	}
	for _, p := range append(slices.Clone(place.Pages), place.Also...) {
		if p.Path != out.Path {
			out.Alternatives = append(out.Alternatives, planCandidate{p.Path, p.Title, p.Link, p.Score})
		}
	}
	for _, h := range got.Duplicates {
		if h.Relation != addition.Same {
			continue
		}
		out.AlreadyInWiki, out.ExistingText = true, h.Existing
		q := fmt.Sprintf("%s already says: “%s”. Add this anyway?", h.Title, h.Existing)
		if !got.NoGoodHome && !slices.ContainsFunc(req.Answered, func(a addition.Answer) bool { return a.Answer == answerAdd || a.Question == q }) {
			out.Questions = append(out.Questions, planQuestion{q, "duplicate", "A second copy drifts from the first when one of them is changed.", []string{answerAdd, answerSkip}, answerSkip})
		}
		break
	}
	return out, nil
}

// excluding reports the paths that start with one of prefixes.
func excluding(prefixes []string) func(path string) bool {
	var clean []string
	for _, p := range prefixes {
		if p = strings.TrimPrefix(strings.TrimSpace(p), "/"); p != "" {
			clean = append(clean, p)
		}
	}
	return func(path string) bool {
		for _, p := range clean {
			if strings.HasPrefix(path, p) {
				return true
			}
		}
		return false
	}
}

// pagesFor are the pages text could go on: what the search finds, and with byWord the
// pages that have the names in it, which a search by meaning can miss.
func (s *server) pagesFor(ctx context.Context, text string, more bool, skip func(*wikitree.Page) bool, byWord bool) ([]addition.Page, error) {
	k := planHits
	if more {
		k = planHitsExcluding
	}
	hits, err := s.searchPages(ctx, text, k)
	if err != nil {
		return nil, err
	}
	var out []addition.Page
	have := func(p *wikitree.Page) bool {
		return slices.ContainsFunc(out, func(a addition.Page) bool { return a.Path == p.Path })
	}
	for _, h := range hits {
		if p := h.page; len(out) < planPages && !skip(p) && !have(p) {
			out = append(out, s.additionPage(p, h.score))
		}
	}
	if !byWord {
		return out, nil
	}
	var rest []addition.Page
	for _, p := range s.pagesByPath() {
		if !skip(p) && !have(p) {
			rest = append(rest, s.additionPage(p, 0))
		}
	}
	return append(out, addition.WithTerms(rest, addition.Terms(text), planByWord)...), nil
}

// servedPage is the published page a path or slug names, nil for none.
func (s *server) servedPage(name string) *wikitree.Page {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pages[strings.TrimSuffix(strings.Trim(name, "/"), ".md")]
}

func (s *server) additionPage(p *wikitree.Page, score float64) addition.Page {
	return addition.Page{Path: p.Path, Title: p.DisplayTitle(), Link: s.pageLink(p.Slug), Body: string(p.Body), Score: score}
}

// modelFor is the model, and the context to ask it under: as the caller, who needs
// their own grant for it and pays.
func (s *server) modelFor(ctx context.Context) (ask.Model, context.Context, error) {
	if s.model == nil {
		return nil, nil, errors.New("wiki: this server has no way to reach a model")
	}
	callerCtx, err := plugin.AsCaller(ctx)
	if err != nil {
		return nil, nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: sign in to ask a model")
	}
	return s.model, callerCtx, nil
}

// wikiErr is err with the plugin's name before it; a refusal keeps its code.
func wikiErr(err error) error {
	var coded *plugin.CodedError
	if errors.As(err, &coded) {
		return plugin.Refusef(coded.Code, "wiki: %s", coded.Message)
	}
	return fmt.Errorf("wiki: %w", err)
}

func (s *server) extractAdditionsTool(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	claims, err := s.extractAdditions(ctx, req.Text)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Claims []addition.Claim `json:"claims"`
	}{claims})
}

// extractAdditions is wiki.extract_additions.
func (s *server) extractAdditions(ctx context.Context, text string) ([]addition.Claim, error) {
	if strings.TrimSpace(text) == "" {
		return nil, errors.New("wiki: text is required")
	}
	if utf8.RuneCountInString(text) > addition.MaxSource {
		return nil, fmt.Errorf("wiki: the text is too long (at most %d characters)", addition.MaxSource)
	}
	model, ctx, err := s.modelFor(ctx)
	if err != nil {
		return nil, err
	}
	claims, err := addition.Extract(ctx, model, text)
	if err != nil {
		return nil, wikiErr(err)
	}
	return claims, nil
}

// additionRequest is one plan to carry out.
type additionRequest struct {
	Path        string             `json:"path"`
	Operation   addition.Operation `json:"operation"`
	AnchorText  string             `json:"anchor_text"`
	Insertion   string             `json:"insertion"`
	Replacement string             `json:"replacement"`
	Rationale   string             `json:"rationale"`
	Text        string             `json:"text"`
	Duplicates  []addition.Hit     `json:"duplicates"`
	SourceQuote string             `json:"source_quote"`
	Answered    []addition.Answer  `json:"answered_questions"`
}

// new is the text the plan brings.
func (r additionRequest) new() string {
	if r.Operation == addition.Replace {
		return r.Replacement
	}
	return r.Insertion
}

// What became of the changes to a page.
const (
	// additionSuggested: they are pending suggestions.
	additionSuggested = "suggested"
	// additionEdited: some are in a table or in code, where no suggestion can stand,
	// so the draft's page has them, with a comment that says so.
	additionEdited = "edited"
)

type appliedPage struct {
	Path   string `json:"path"`
	Link   string `json:"link"`
	Status string `json:"status"`
}

// appliedTogether are additions that became one suggestion.
type appliedTogether struct {
	Path      string `json:"path"`
	Additions []int  `json:"additions"`
}

type rejectedAddition struct {
	Index int    `json:"index"`
	Path  string `json:"path"`
	// With is the addition it rewrites the words of, when that is why.
	With  *int   `json:"with,omitempty"`
	Error string `json:"error"`
}

// applied is wiki.apply_additions' answer. Additions are named by their place in the
// request, from 0.
type applied struct {
	Draft     string             `json:"draft"`
	DraftName string             `json:"draft_name"`
	Pages     []appliedPage      `json:"pages"`
	Merged    []appliedTogether  `json:"merged,omitempty"`
	Rejected  []rejectedAddition `json:"rejected,omitempty"`
}

func (s *server) applyAdditionTool(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		additionRequest
		DraftName string `json:"draft_name"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	out, err := s.applyAdditions(ctx, []additionRequest{req.additionRequest}, req.DraftName)
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Draft     string `json:"draft"`
		DraftName string `json:"draft_name"`
		appliedPage
	}{out.Draft, out.DraftName, out.Pages[0]})
}

func (s *server) applyAdditionsTool(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Additions []additionRequest `json:"additions"`
		DraftName string            `json:"draft_name"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	out, err := s.applyAdditions(ctx, req.Additions, req.DraftName)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// pageAdditions are the changes to one page, worked out and not yet written.
type pageAdditions struct {
	path   string
	base   string // the page's version they were worked out on
	source string // the file with the edits that cannot be suggestions, "" for none
	review editors.Review
}

// applyAdditions carries out plans in a new draft.
//
// **Ensures:** each plan is checked against its page as it is published now. Every
// change is a pending suggestion by the caller with a comment that says why, or is in
// the draft's page when it cannot be one. Nothing is published. When none can be made
// there is no draft.
// **On an error after the draft was made:** the draft is discarded again.
func (s *server) applyAdditions(ctx context.Context, reqs []additionRequest, draftName string) (applied, error) {
	if len(reqs) == 0 {
		return applied{}, errors.New("wiki: there is nothing to add")
	}
	if len(reqs) > maxAdditions {
		return applied{}, fmt.Errorf("wiki: at most %d additions go in one draft", maxAdditions)
	}
	who, err := s.reviewer(ctx, true)
	if err != nil {
		return applied{}, err
	}
	drafter, err := s.drafter()
	if err != nil {
		return applied{}, err
	}
	if _, err := s.draftFiles(); err != nil {
		return applied{}, err
	}

	var out applied
	var firstErr error
	reject := func(i int, with *int, err error) {
		firstErr = cmp.Or(firstErr, err)
		out.Rejected = append(out.Rejected, rejectedAddition{i, reqs[i].Path, with, strings.TrimPrefix(err.Error(), "wiki: ")})
	}
	var files []string
	byFile := map[string][]int{}
	for i, r := range reqs {
		file, err := s.pageFile(ctx, "", r.Path)
		if err != nil {
			reject(i, nil, err)
			continue
		}
		if byFile[file] == nil {
			files = append(files, file)
		}
		byFile[file] = append(byFile[file], i)
	}
	var pages []pageAdditions
	for _, file := range files {
		p, err := s.workOut(ctx, file, reqs, byFile[file], who, &out, reject)
		if err != nil {
			return applied{}, err
		}
		if p != nil {
			pages = append(pages, *p)
		}
	}
	slices.SortFunc(out.Rejected, func(a, b rejectedAddition) int { return cmp.Compare(a.Index, b.Index) })
	if len(pages) == 0 {
		return applied{}, firstErr
	}

	name := strings.TrimSpace(draftName)
	if name == "" {
		name = additionDraftName(reqs)
	}
	if out.Draft, err = s.additionDraft(ctx, drafter, name, pages); err != nil {
		return applied{}, err
	}
	out.DraftName = name
	if err := s.suggestAdditions(ctx, out.Draft, pages, who); err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if derr := drafter.DiscardDraft(cleanup, out.Draft); derr != nil {
			log.Printf("wiki: discard draft %s, whose suggestions could not be saved: %v", out.Draft, derr)
		}
		s.announce(out.Draft, "", nil)
		return applied{}, fmt.Errorf("wiki: save the suggestions: %w", err)
	}
	return out, nil
}

// workOut makes the edits of file that the requests in which ask for, and adds what
// became of them to out. It is nil when none could be made.
func (s *server) workOut(ctx context.Context, file string, reqs []additionRequest, which []int, who *reviewer, out *applied, reject func(int, *int, error)) (*pageAdditions, error) {
	raw, err := s.src.Read(ctx, file)
	if err != nil {
		return nil, fmt.Errorf("wiki: read %s: %w", file, err)
	}
	page, err := wikitree.ParsePage(file, raw)
	if err != nil {
		return nil, fmt.Errorf("wiki: read %s: %w", file, err)
	}
	body := string(page.Body)

	var edits []addition.Edit
	for {
		changes := make([]addition.Change, len(which))
		for n, i := range which {
			changes[n] = addition.Change{Operation: reqs[i].Operation, Anchor: reqs[i].AnchorText, New: reqs[i].new()}
		}
		var clashes []addition.Collision
		edits, clashes, err = addition.Fold(body, changes)
		var misfit *addition.Misfit
		if errors.As(err, &misfit) {
			reject(which[misfit.Index], nil, fmt.Errorf("wiki: the change does not fit the page %s as it is now: %w", file, misfit))
			which = slices.Delete(slices.Clone(which), misfit.Index, misfit.Index+1)
			continue
		} else if err != nil {
			return nil, err
		}
		for _, c := range clashes {
			with := which[c.With]
			reject(which[c.Index], &with, addition.Collision{Index: which[c.Index], With: with})
		}
		break
	}
	if len(edits) == 0 {
		return nil, nil
	}

	// What cannot be a suggestion goes into the page first, as the suggestions are on
	// the page the draft has.
	p := pageAdditions{path: file, base: backend.BlobVersion(raw)}
	var direct, rest []addition.Edit
	moved := 0
	for _, e := range edits {
		switch _, err := addition.Suggest(body, e, who.id, who.now()); {
		case errors.Is(err, addition.ErrNotSuggested):
			direct = append(direct, e)
			moved += len(e.Text) - (e.To - e.From)
		case err != nil:
			return nil, fmt.Errorf("wiki: suggest a change to %s: %w", file, err)
		default:
			e.From, e.To = e.From+moved, e.To+moved
			rest = append(rest, e)
		}
	}
	comment := func(e addition.Edit) string {
		var notes []addition.Note
		var folded []int
		for _, n := range e.Changes {
			i := which[n]
			r := reqs[i]
			folded = append(folded, i)
			notes = append(notes, addition.Note{Text: cmp.Or(strings.TrimSpace(r.Text), r.new()), Rationale: r.Rationale, Duplicates: r.Duplicates, Quote: r.SourceQuote, Answered: r.Answered})
		}
		if len(folded) > 1 {
			out.Merged = append(out.Merged, appliedTogether{file, folded})
		}
		return addition.Comment(notes)
	}
	note := func(anchor editors.ReviewAnchor, text string) {
		p.review.Comments = append(p.review.Comments, editors.ReviewThread{ID: newUUID(), Anchor: anchor, Text: text, Open: true})
	}
	done := appliedPage{Path: file, Link: s.pageLink(page.Slug), Status: additionSuggested}
	if len(direct) > 0 {
		body = addition.Apply(body, direct)
		p.source, done.Status = page.Front+body, additionEdited
	}
	for _, e := range direct {
		note(editors.ReviewAnchor{Block: "doc"}, "This change is in the page already, because it cannot be shown as a suggestion there (as in a table or in code): “"+strings.TrimSpace(e.Text)+"”\n\n"+comment(e))
	}
	for _, e := range rest {
		sugs, err := addition.Suggest(body, e, who.id, who.now())
		if err != nil {
			return nil, fmt.Errorf("wiki: suggest a change to %s: %w", file, err)
		}
		p.review.Suggestions = append(p.review.Suggestions, sugs...)
		note(suggestionAnchor(sugs), comment(e))
	}
	out.Pages = append(out.Pages, done)
	return &p, nil
}

// suggestionAnchor puts a comment on what sugs brings, or else takes away.
func suggestionAnchor(sugs []editors.ReviewSuggestion) editors.ReviewAnchor {
	for _, g := range sugs {
		if first, _, _ := strings.Cut(g.Text, "\n"); strings.TrimSpace(first) != "" {
			return editors.ReviewAnchor{Block: g.Anchor.Block, Quote: first, In: g.ID}
		}
	}
	return sugs[0].Anchor
}

// additionDraftName is what the draft of a change is called.
func additionDraftName(reqs []additionRequest) string {
	if len(reqs) > 1 {
		return fmt.Sprintf("Add %d facts", len(reqs))
	}
	text := []rune(strings.Join(strings.Fields(cmp.Or(strings.TrimSpace(reqs[0].Text), reqs[0].new())), " "))
	if len(text) > 50 {
		text = append(text[:50], '…')
	}
	return "Add: " + string(text)
}

// additionDraft makes the draft, with the pages that have edits of their own.
func (s *server) additionDraft(ctx context.Context, drafter backend.Drafter, name string, pages []pageAdditions) (string, error) {
	job := saveJob{draftName: name, message: name}
	for i := range pages {
		if p := &pages[i]; p.source != "" {
			job.files = append(job.files, fileSave{path: p.path, source: &p.source, base: &p.base})
		}
	}
	if len(job.files) == 0 {
		d, err := drafter.CreateDraft(ctx, name)
		if err != nil {
			return "", fmt.Errorf("wiki: create draft: %w", err)
		}
		return d.ID, nil
	}
	saved, err := s.saveFiles(ctx, job)
	switch {
	case err != nil:
		return "", err
	case saved.Status == statusInvalid:
		return "", fmt.Errorf("wiki: the change was not made: %s", describeNewErrors(saved.NewErrors))
	case saved.Status != statusSaved:
		return "", errors.New("wiki: the change was not made: the page was changed at the same time; plan it again")
	}
	return saved.Draft, nil
}

// suggestAdditions writes the suggestions and comments to the draft.
func (s *server) suggestAdditions(ctx context.Context, draft string, pages []pageAdditions, who *reviewer) error {
	var changes []reviewChange
	var paths []string
	for i := range pages {
		if !canReview(pages[i].path) {
			return fmt.Errorf("%s cannot have suggestions", pages[i].path)
		}
		changes = append(changes, reviewChange{path: pages[i].path, sent: &pages[i].review})
		paths = append(paths, pages[i].path)
	}
	defer s.lockReview(draft)()
	if _, _, err := s.writeReviews(ctx, draft, changes, who); err != nil {
		return err
	}
	s.announce(draft, "", paths)
	return nil
}

// passageHit is a page the search found, with the passage it found it by.
type passageHit struct {
	page    *wikitree.Page
	section string // its heading
	text    string
	score   float64
}

// searchPages runs the search plugin as the caller over this repository alone, best
// first. A result that is no page any more is left out.
//
// **Requires:** ctx is under plugin.AsCaller.
func (s *server) searchPages(ctx context.Context, query string, k int) ([]passageHit, error) {
	if s.searchClient == nil || s.callerBearer == nil {
		return nil, errors.New(`wiki: search is not configured (WIKI_SEARCH_REPO_ID is "-")`)
	}
	var resp struct {
		Results []struct {
			SectionTitle string  `json:"section_title"`
			Excerpt      string  `json:"excerpt"`
			Path         string  `json:"path"`
			Score        float64 `json:"score"`
		} `json:"results"`
	}
	if err := s.searchClient.query(ctx, s.callerBearer(ctx), map[string]any{
		"query": query, "k": k, "mode": "hybrid",
		"allowed_repos": []string{s.searchClient.repoID},
		"include":       map[string]any{"results": true, "content": "full"},
	}, &resp); err != nil {
		return nil, err
	}
	var out []passageHit
	for _, r := range resp.Results {
		if p := s.servedPage(r.Path); p != nil {
			out = append(out, passageHit{p, r.SectionTitle, r.Excerpt, r.Score})
		}
	}
	return out, nil
}
