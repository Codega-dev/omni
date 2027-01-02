package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"example.com/omni/plugin"
)

// This file keeps what people say of a search, and what the wiki could not answer, in
// WikiSearchFeedback (wiki.dsl): the list of what is missing or hard to find.

// feedbackRow is one row of WikiSearchFeedback.
type feedbackRow struct {
	Kind      string `json:"kind"` // reported or unanswered
	Repo      string `json:"repo,omitempty"`
	Query     string `json:"query"`
	PagePath  string `json:"pagePath,omitempty"`
	PageTitle string `json:"pageTitle,omitempty"`
	Comment   string `json:"comment,omitempty"`
	UserID    string `json:"userId,omitempty"`
	Email     string `json:"email,omitempty"`
}

const (
	feedbackInsertDoc = `mutation($input: WikiSearchFeedbackCreateInput!) { createWikiSearchFeedback(input: $input) { id } }`
	feedbackMost      = 2000
)

// searchFeedback is wiki.search.feedback.
//
// **Ensures:** who says it is who the server vouches for, never what the request says. A
// text longer than feedbackMost bytes is cut.
// **On no table:** an error that says an operator has to apply the schema.
func (s *server) searchFeedback(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Kind    string `json:"kind"`
		Query   string `json:"query"`
		Path    string `json:"path"`
		Comment string `json:"comment"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Kind == "" {
		req.Kind = "reported"
	}
	if req.Kind != "reported" && req.Kind != "unanswered" {
		return nil, fmt.Errorf("wiki: unknown kind of feedback %q (reported or unanswered)", req.Kind)
	}
	row := feedbackRow{Kind: req.Kind, Query: feedbackText(req.Query), PagePath: feedbackText(req.Path), Comment: feedbackText(req.Comment)}
	if row.Query == "" {
		return nil, errors.New("wiki: query is required")
	}
	if id, ok := plugin.IdentityFromContext(ctx); ok {
		row.UserID, row.Email = id.UserID, id.Email
	}
	s.mu.RLock()
	if p := s.pages[strings.TrimSuffix(row.PagePath, ".md")]; p != nil {
		row.PageTitle = p.DisplayTitle()
	}
	s.mu.RUnlock()
	if row.Repo = s.repo; row.Repo == "" && s.searchClient != nil {
		row.Repo = s.searchClient.repoID
	}
	if s.keepFeedback == nil {
		return nil, errors.New("wiki: this wiki keeps no feedback")
	}
	if err := s.keepFeedback(ctx, row); err != nil {
		if strings.Contains(err.Error(), `Cannot query field "createWikiSearchFeedback"`) || strings.Contains(err.Error(), `Unknown type "WikiSearchFeedback`) {
			return nil, errors.New("wiki: feedback is unavailable: an operator must apply the wiki plugin's schema first")
		}
		return nil, fmt.Errorf("wiki: keep the feedback: %w", err)
	}
	return json.Marshal(map[string]any{"ok": true, "message": "Thank you. Whoever looks after the wiki can read this now."})
}

func feedbackText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= feedbackMost {
		return s
	}
	n := feedbackMost
	for !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// feedbackIn keeps feedback through the server's API, with the plugin's own key: no role
// needs a grant on the table.
func feedbackIn(c *plugin.Client) func(context.Context, feedbackRow) error {
	return func(ctx context.Context, row feedbackRow) error {
		return c.Mutation(plugin.AsSelf(ctx), feedbackInsertDoc, map[string]any{"input": row}, nil)
	}
}
