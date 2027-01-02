package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"example.com/omni/plugin"
)

// The pages wiki_index and search_reports (pages/), for whoever looks after the wiki: its
// repositories, each to be sent to the search index again, and what people said of a search.

// repoRows are the repositories of wiki.repos that the caller may send to the search index
// again, as rows. There are none for a reader, and then the page shows nothing.
func repoRows(all []wikiRepository, w plugin.Window) map[string]any {
	all = slices.DeleteFunc(slices.Clone(all), func(r wikiRepository) bool { return !r.Access.Reindex })
	part, total := plugin.Cut(all, w)
	rows := []plugin.Row{}
	for i, r := range part {
		rows = append(rows, plugin.Row{Key: "repo:" + r.Repo, Label: r.Title, Detail: r.Description,
			Record: map[string]any{"repo": r.Repo, "after": w.Offset+i > 0, "described": r.Description != ""}})
	}
	return map[string]any{"rows": rows, "total": total, "listed": total > 0}
}

// feedbackListMost is how many of the last reports are listed.
const feedbackListMost = 200

const feedbackListDoc = `query($limit: Int) { wikiSearchFeedback(orderBy: [{field: CREATED_AT, direction: DESC}], limit: $limit) {
	id kind query pagePath pageTitle comment email createdAt } }`

// feedbackReport is a row of WikiSearchFeedback as it is read.
type feedbackReport struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	Query     string    `json:"query"`
	PagePath  string    `json:"pagePath"`
	PageTitle string    `json:"pageTitle"`
	Comment   string    `json:"comment"`
	Email     string    `json:"email"`
	CreatedAt time.Time `json:"createdAt"`
}

// feedbackFrom reads the last reports through the server's API as the caller, never with the
// plugin's own key, so the table's own rights decide who reads them: they say who asked what.
//
// **On no caller token:** plugin.ErrNoCaller, with nothing sent.
func feedbackFrom(c *plugin.Client) func(context.Context) ([]feedbackReport, error) {
	return func(ctx context.Context) ([]feedbackReport, error) {
		var out struct {
			WikiSearchFeedback []feedbackReport `json:"wikiSearchFeedback"`
		}
		asked, err := plugin.AsCaller(ctx)
		if err != nil {
			return nil, err
		}
		raw, err := c.Execute(asked, feedbackListDoc, map[string]any{"limit": feedbackListMost})
		if err != nil {
			return nil, err
		}
		err = json.Unmarshal(raw, &out)
		return out.WikiSearchFeedback, err
	}
}

// searchReports is wiki.search.reports: what people reported about a search, and the
// questions without an answer, the newest first, as the rows of a list.
//
// **On no table:** an error that says an operator has to apply the schema.
func (s *server) searchReports(ctx context.Context, body []byte) ([]byte, error) {
	var w plugin.Window
	if len(body) > 0 {
		if err := json.Unmarshal(body, &w); err != nil {
			return nil, err
		}
	}
	if s.readFeedback == nil {
		return nil, errors.New("wiki: this wiki keeps no feedback")
	}
	all, err := s.readFeedback(ctx)
	if err != nil {
		if strings.Contains(err.Error(), `Cannot query field "wikiSearchFeedback"`) {
			return nil, errors.New("wiki: feedback is unavailable: an operator must apply the wiki plugin's schema first")
		}
		return nil, err
	}
	part, total := plugin.Cut(all, w)
	rows := []plugin.Row{}
	for i, r := range part {
		about := []string{w.Time(r.CreatedAt).Format("2 Jan 2006, 15:04"), cmp.Or(r.Email, "somebody")}
		if page := cmp.Or(r.PageTitle, r.PagePath); page != "" {
			about = append(about, "about “"+page+"”")
		}
		record := map[string]any{"after": w.Offset+i > 0, "more": r.Comment, "state": "Reported", "tone": "warning"}
		if strings.EqualFold(r.Kind, "unanswered") {
			record["state"], record["tone"] = "No answer", "default"
		}
		rows = append(rows, plugin.Row{Key: r.ID, Label: r.Query, Detail: strings.Join(about, " · "), Record: record})
	}
	return json.Marshal(map[string]any{"rows": rows, "total": total, "read": true, "listed": total > 0, "none": total == 0})
}
