package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"example.com/omni-plugin-search/internal/embedqueue"
	"example.com/omni/plugin"
)

// The pages search_index and overlap (pages/), for whoever looks after the index: whether
// everything is in it, and what one repository says more than once. Their lists ask
// search.embed.status and search.overlap with "rows"; which repositories there are to ask
// about is search.overlap's to say too, so that who may not ask does not see the card.

// embedRows says how the queue stands. While something waits it has the page ask again.
func embedRows(st embedqueue.Status) map[string]any {
	says := "Every passage is in the index."
	if st.Pending > 0 {
		says = counted(int(st.Pending), "passage waits", "passages wait") + " to be found by meaning; they are found by their words already."
	}
	if st.Failed > 0 {
		says += " " + counted(int(st.Failed), "passage", "passages") + " could not be indexed by meaning."
	}
	out := map[string]any{"rows": []plugin.Row{}, "says": says, "read": true}
	if st.Pending > 0 {
		out["again"] = 5
	}
	return out
}

// overlapRows are the groups as rows, the passages of each below its heading.
func overlapRows(groups []overlapGroup, total, passages, waiting int, w plugin.Window) map[string]any {
	says := counted(total, "group", "groups") + " in " + counted(passages, "passage", "passages") + "."
	if total == 0 {
		says = "Nothing is said twice in " + counted(passages, "passage", "passages") + "."
	}
	if total > len(groups) {
		says += " The largest " + strconv.Itoa(len(groups)) + " are shown."
	}
	if waiting > 0 {
		says += " " + counted(waiting, "passage is", "passages are") + " not indexed yet and left out."
	}
	part, shown := plugin.Cut(groups, w)
	rows := []plugin.Row{}
	for i, g := range part {
		var pages, texts, ids []string
		for _, p := range g.Passages {
			if !slices.Contains(pages, p.Path) {
				pages = append(pages, p.Path)
			}
			ids, texts = append(ids, p.DocID+"#"+p.Anchor), append(texts, p.Path+"\n"+p.Excerpt)
		}
		record := map[string]any{"after": w.Offset+i > 0, "texts": strings.Join(texts, "\n\n"), "state": "", "tone": "default"}
		if g.FiguresDiffer {
			record["state"], record["tone"] = "Figures differ", "warning"
		}
		first := g.Passages[0]
		rows = append(rows, plugin.Row{Key: strings.Join(ids, " "), Label: cmp.Or(first.Title, first.Path),
			Detail: fmt.Sprintf("%s · %d %% alike · %s", counted(len(g.Passages), "passage", "passages"), int(g.Similarity*100), strings.Join(pages, ", ")), Record: record})
	}
	return map[string]any{"rows": rows, "total": shown, "says": says, "listed": shown > 0}
}

// repoRows are the repositories that the caller sees, as the options of the page's
// choice.
func (s *server) repoRows(ctx context.Context) (plugin.Rows, error) {
	sees := s.seer(ctx)
	repos, err := s.db.ListRepos(ctx)
	out := plugin.Rows{Rows: []plugin.Row{}}
	for _, r := range repos {
		if sees(r) {
			out.Rows = append(out.Rows, plugin.Row{Key: r.RepoID, Label: cmp.Or(r.DisplayName, r.RepoID)})
		}
	}
	out.Total = len(out.Rows)
	return out, err
}

func counted(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}

// asksRows reports whether a page's list asks: a request with "rows".
func asksRows(body []byte) bool {
	var req struct {
		Rows bool `json:"rows"`
	}
	return len(body) > 0 && json.Unmarshal(body, &req) == nil && req.Rows
}
