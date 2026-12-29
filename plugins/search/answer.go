package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-search/internal/answer"
	"example.com/omni-plugin-search/internal/db"
	"example.com/omni-plugin-search/internal/search"
)

// This file is search.answer: a question in, a grounded answer and its sources out, in one
// call. search.summarize writes free text over the hits of an earlier query; this says of
// every part of the question whether the documents answer it, and on which passages it
// rests, so a client can show "not found" instead of a guess.

const (
	answerDefaultK = 6
	answerMaxK     = 10
	// answerPartK is how many passages the search for one part of a question keeps, and
	// answerMaxPassages how many a split question may put before the model.
	answerPartK       = 3
	answerMaxPassages = 14
	// answerMaxTokens is room for six answered parts and their sum.
	answerMaxTokens = 2048
)

var (
	// answerBudget is the time for a whole call. The server gives it a minute
	// (cmd/omni pluginShim.Timeouts), and an answer after that reaches nobody.
	answerBudget = 55 * time.Second
	// answerSplitBudget is the splitting's share. It only makes the answer better, so it
	// must not use up the time the answer needs.
	answerSplitBudget = 12 * time.Second
	answerTiming      = answer.Timing{Each: 45 * time.Second, Again: 20 * time.Second}
)

// answerPassage is one passage an answer may rest on. Its number is its place in the list,
// from 1.
type answerPassage struct {
	RepoID       string `json:"repo_id"`
	DocID        string `json:"doc_id"`
	SectionTitle string `json:"section_title"`
	Breadcrumb   string `json:"breadcrumb"`
	Anchor       string `json:"anchor"`
	URL          string `json:"url"`
	Path         string `json:"path"`
	StartLine    int    `json:"start_line"`
	EndLine      int    `json:"end_line"`
	Excerpt      string `json:"excerpt"`
	// Parts are the searches that found it: 0 is the whole question's, n part n's.
	Parts []int `json:"parts"`
}

// answerQuestion is search.answer.
//
// **Requires:** a question of at most answer.MaxQuestionBytes, instructions and style
// within theirs.
// **Ensures:** what the caller may not see is neither read nor cited; the search text is
// only ever the question or a part of it, never the style or the instructions; without a
// single passage no model is asked and the answer is "none".
// **On a failed split:** the question is answered as one part.
// **On a failed or unreadable answer:** an error, never an empty answer.
func (s *server) answerQuestion(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Question     string   `json:"question"`
		AllowedRepos []string `json:"allowed_repos"`
		Docs         []string `json:"docs"`
		ExcludeDocs  []string `json:"exclude_docs"`
		K            int      `json:"k"`
		Style        string   `json:"style"`
		Instructions string   `json:"instructions"`
		// Split takes a question that asks several things apart first.
		Split bool `json:"split"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		name string
		text *string
		most int
	}{
		{"question", &req.Question, answer.MaxQuestionBytes},
		{"style", &req.Style, answer.MaxStyleBytes},
		{"instructions", &req.Instructions, answer.MaxInstructionsBytes},
	} {
		*f.text = strings.TrimSpace(*f.text)
		if len(*f.text) > f.most {
			return nil, fmt.Errorf("answer: %s is %d bytes, over the %d-byte limit", f.name, len(*f.text), f.most)
		}
	}
	if req.Question == "" {
		return nil, fmt.Errorf("answer: question is required")
	}
	if req.K <= 0 {
		req.K = answerDefaultK
	}
	req.K = min(req.K, answerMaxK)
	if !s.llm.Configured() {
		return nil, fmt.Errorf("answer: no model is configured (LLM_ENDPOINT)")
	}
	if err := aiAllowed(ctx); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, answerBudget)
	defer cancel()
	ask := func(ctx context.Context, system, user string) (string, error) {
		r, err := s.llm.Ask(ctx, system, user, answerMaxTokens)
		s.reportSpend(ctx, r.CostCents)
		return r.Text, err
	}

	parts := []string{req.Question}
	if req.Split {
		short, cancel := context.WithTimeout(ctx, answerSplitBudget)
		split, err := answer.Split(short, ask, req.Question, req.Style)
		cancel()
		if err != nil {
			log.Printf("search: answer: %v", err)
		}
		parts = split
	}

	find := func(text string, k int) ([]search.KNNResult, map[string]db.Repo, error) {
		return s.retrieve(ctx, retrieval{query: text, k: k, repos: req.AllowedRepos,
			docs: search.DocFilter{Only: req.Docs, Except: req.ExcludeDocs}})
	}
	var ofParts [][]search.KNNResult
	var wg sync.WaitGroup
	if len(parts) > 1 {
		ofParts = make([][]search.KNNResult, len(parts))
		for i, p := range parts {
			wg.Go(func() {
				hits, _, err := find(p, answerPartK)
				if err != nil {
					log.Printf("search: answer: search for a part: %v", err)
				}
				ofParts[i] = hits
			})
		}
	}
	whole, repoByID, err := find(req.Question, req.K)
	wg.Wait()
	if err != nil {
		return nil, err
	}
	limit := req.K
	if len(parts) > 1 {
		limit = answerMaxPassages
	}
	type chunk struct {
		repo, doc string
		index     int
	}
	hits, found := answer.Interleave(whole, ofParts, limit, func(r search.KNNResult) chunk {
		return chunk{r.RepoID, r.DocID, r.ChunkIndex}
	})

	passages := make([]answerPassage, len(hits))
	q := answer.Question{Text: req.Question, Parts: parts, Style: req.Style, Instructions: req.Instructions}
	for i, r := range hits {
		p := answerPassage{
			RepoID: r.RepoID, DocID: r.DocID, SectionTitle: r.SectionTitle,
			Breadcrumb: buildBreadcrumb(r.SectionParents, r.SectionTitle),
			Path:       r.Path, StartLine: r.StartLine, EndLine: r.EndLine,
			Excerpt: excerpt(r.Content, 300), Parts: found[i],
		}
		if r.SectionAnchor != "" {
			p.Anchor = "#" + r.SectionAnchor
		}
		p.URL = buildURL(repoByID[r.RepoID].BaseURL, r.Path, p.Anchor)
		passages[i] = p
		q.Passages = append(q.Passages, answer.Passage{Title: p.Path + " > " + p.Breadcrumb, Text: r.Content, Found: found[i]})
	}

	out := answer.Unanswered(parts)
	if len(hits) > 0 {
		if out, err = answer.Write(ctx, ask, answerTiming, q); err != nil {
			return nil, fmt.Errorf("answer: %w", err)
		}
	}
	return jsonOK(struct {
		answer.Answer
		Passages []answerPassage `json:"passages"`
	}{out, passages})
}

// answerRules is search.answer.rules: how answers are written when nobody says, and what
// they always keep to, for a client that lets people write the style.
func (s *server) answerRules(context.Context, []byte) ([]byte, error) {
	return jsonOK(map[string]any{
		"default_style":          answer.DefaultStyle,
		"rules":                  answer.Rules,
		"max_question_bytes":     answer.MaxQuestionBytes,
		"max_style_bytes":        answer.MaxStyleBytes,
		"max_instructions_bytes": answer.MaxInstructionsBytes,
		"available":              s.llm.Configured(),
	})
}
