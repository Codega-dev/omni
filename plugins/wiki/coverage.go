package main

import (
	"context"
	"encoding/json"
	"fmt"

	"example.com/omni-plugin-wiki/internal/coverage"
	"example.com/omni-plugin-wiki/internal/wikitree"
)

const wikiCheckCoverageDescription = `Find out whether the wiki already states every fact of a question and its answer, such as an answer once given to a customer, before the answer is thrown away or its facts are added. Compares facts, not wording. The verdict is covered (each fact that can be checked is quoted from the wiki), partial (missing_facts has each absent one as a sentence to add; each was searched for again by its own words), contradicts (the wiki says something else; contradictions has its words) or missing (nothing on the subject). Plans and offers, claims that repeat a supported one, one named customer's own arrangements and sales talk are in skipped_facts and never count as missing. exclude_prefixes keeps a store of old answers from being its own proof. Returns JSON. Asks a model twice at most, which can take a minute. Read-only.`

const wikiCheckCoverageSchema = `{"type":"object","properties":{` +
	`"question":{"type":"string","description":"the question that was asked"},` +
	`"answer":{"type":"string","description":"the answer whose facts should be in the wiki, at most 12000 characters"},` +
	`"exclude_prefixes":{"type":"array","items":{"type":"string"},"description":"leave out pages whose path starts with one of these, e.g. answers/"},` +
	`"k":{"type":"integer","description":"how many passages to judge by; default 6, at most 10"},` +
	`"recheck":{"type":"boolean","description":"false skips the second search for each missing fact"}}` +
	`,"required":["question","answer"]}`

// checkCoverageTool is wiki.check_coverage (internal/coverage). It writes nothing.
func (s *server) checkCoverageTool(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Question        string   `json:"question"`
		Answer          string   `json:"answer"`
		ExcludePrefixes []string `json:"exclude_prefixes"`
		K               int      `json:"k"`
		Recheck         *bool    `json:"recheck"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if err := coverage.Valid(req.Question, req.Answer); err != nil {
		return nil, fmt.Errorf("wiki: %w", err)
	}
	model, ctx, err := s.modelFor(ctx)
	if err != nil {
		return nil, err
	}
	if !s.isLoaded() {
		return nil, s.waitingErr()
	}
	r, err := coverage.Check(ctx, model, wikiFinder{s, excluding(req.ExcludePrefixes)}, req.Question, req.Answer, req.K, req.Recheck == nil || *req.Recheck)
	if err != nil {
		return nil, wikiErr(err)
	}
	return json.Marshal(r)
}

// wikiFinder finds passages in the published pages of one repository, less those that
// are excluded.
type wikiFinder struct {
	s        *server
	excluded func(path string) bool
}

var _ coverage.Finder = wikiFinder{}

// Search implements coverage.Finder.
func (f wikiFinder) Search(ctx context.Context, text string, k int) ([]coverage.Passage, error) {
	hits, err := f.s.searchPages(ctx, text, planHitsExcluding) // more than k: some are left out
	if err != nil {
		return nil, err
	}
	var out []coverage.Passage
	for _, h := range hits {
		if len(out) == k || f.excluded(h.page.Path) {
			continue
		}
		name := h.page.DisplayTitle()
		if h.section != "" && h.section != name {
			name += ": " + h.section
		}
		out = append(out, coverage.Passage{Path: h.page.Path, Link: f.s.pageLink(h.page.Slug), Section: name, Text: h.text})
	}
	return out, nil
}

// Words implements coverage.Finder.
func (f wikiFinder) Words(fact string) []coverage.Passage {
	var pages []coverage.Page
	for _, p := range f.s.pagesByPath() {
		if !f.excluded(p.Path) {
			pages = append(pages, wordsPage(f.s, p))
		}
	}
	return coverage.InWords(fact, pages)
}

func wordsPage(s *server, p *wikitree.Page) coverage.Page {
	return coverage.Page{Path: p.Path, Link: s.pageLink(p.Slug), Title: p.DisplayTitle(), Body: string(p.Body)}
}
