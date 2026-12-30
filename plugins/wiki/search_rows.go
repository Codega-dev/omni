package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"path"
	"slices"
	"strings"

	"example.com/omni/plugin"
)

// The rows of the page search.glimmer.go. The page is in this plugin and not in the search
// plugin, which knows passages of documents: which pages a reader has, their titles and
// headings, the guides to look in and the report about a search are the wiki's.

// unlistedScope is the choice of the pages that no guide has. No guide's path starts so.
const unlistedScope = ":unlisted"

// The parts of the page, as "rows" of wiki.search.query names them.
const (
	rowsWays   = "ways"   // the ways to search that are on
	rowsWriter = "writer" // one row where a model writes an answer
	rowsHits   = "hits"   // what one way found
)

// searchPart is what the page asks wiki.search.query for.
type searchPart struct {
	Rows  string   `json:"rows"`
	Query string   `json:"query"`
	Smart bool     `json:"smart"`
	Word  bool     `json:"word"`
	Title bool     `json:"title"`
	Mode  string   `json:"mode"`
	Lang  string   `json:"lang"`
	In    []string `json:"in"` // guides, and unlistedScope
	plugin.Window
}

// scopeOf is the choice in as a scope.
func scopeOf(in []string, lang string) searchScope {
	sc := searchScope{Lang: lang, Unlisted: slices.Contains(in, unlistedScope)}
	sc.Guides = slices.DeleteFunc(slices.Clone(in), func(g string) bool { return g == unlistedScope })
	return sc
}

// searchWays is what the page shows before anything is found. Title and Hint are said in
// place of results when nothing is looked for.
type searchWays struct {
	None     bool   `json:"none"`
	Searched bool   `json:"searched"`
	Query    string `json:"query"`
	Title    string `json:"title"`
	Hint     string `json:"hint"`
	plugin.Rows
}

var wayNames = map[string]string{"smart": "By meaning", "word": "By word", "title": "By title"}

// searchRows answers a part of the page.
func (s *server) searchRows(ctx context.Context, p searchPart) (any, error) {
	p.Query = strings.TrimSpace(p.Query)
	switch p.Rows {
	case rowsWays, rowsWriter:
		return s.waysOf(ctx, p), nil
	case rowsHits:
		return s.hitRows(ctx, p)
	}
	return nil, fmt.Errorf("wiki: unknown rows %q (%s, %s or %s)", p.Rows, rowsWays, rowsWriter, rowsHits)
}

func (s *server) waysOf(ctx context.Context, p searchPart) searchWays {
	out := searchWays{Query: p.Query, Title: "Search the pages",
		Hint: "Ask a question, or type words that are in a page. *text* finds it inside longer words too."}
	out.Rows.Rows = []plugin.Row{}
	if p.Query == "" {
		out.None = true
		return out
	}
	var can struct{ Smart, Answers bool }
	if p.Smart {
		can.Smart, can.Answers, _ = s.searchCan(ctx)
	}
	add := func(key string, record map[string]any) {
		out.Rows.Rows = append(out.Rows.Rows, plugin.Row{Key: key, Record: record})
	}
	if p.Rows == rowsWriter {
		if out.Searched = can.Answers; can.Answers {
			add("answer", nil)
		}
	} else {
		for _, way := range []struct {
			mode string
			on   bool
		}{{"smart", can.Smart}, {"word", p.Word}, {"title", p.Title}} {
			if way.on {
				add(way.mode, map[string]any{"waiting": wayNames[way.mode] + ": searching…"})
			}
		}
		if out.Searched = len(out.Rows.Rows) > 0; !out.Searched {
			out.None, out.Title, out.Hint = true, "No way to search is on", "Switch one on above."
		}
	}
	out.Total = len(out.Rows.Rows)
	return out
}

// searchFound is what one way to search found, with Title saying how much that is.
type searchFound struct {
	Title string `json:"title"`
	plugin.Rows
}

func (s *server) hitRows(ctx context.Context, p searchPart) (searchFound, error) {
	name := wayNames[p.Mode]
	hits, total, err := s.lookFor(ctx, p.Mode, p.Query, 0, scopeOf(p.In, p.Lang))
	if err != nil {
		if name != "" {
			err = fmt.Errorf("%s: %w", name, err)
		}
		return searchFound{}, err
	}
	out := searchFound{Rows: plugin.Rows{Rows: []plugin.Row{}}}
	part, listed := plugin.Cut(hits, p.Window)
	out.Total = listed
	seen := map[string]int{} // by meaning a page comes more than once
	for _, h := range part {
		out.Rows.Rows = append(out.Rows.Rows, hitRow(h, seen, p.Mode == "smart"))
	}
	switch {
	case total == 0:
		out.Title = name + ": nothing"
	case p.Mode == "smart":
		out.Title = name + ": the closest places first"
	default:
		out.Title = name + ": " + numbered(total, "page")
		if listed < total {
			out.Title += fmt.Sprintf(", the first %d here", listed)
		}
	}
	return out, nil
}

// hitRow is a page that was found, with a row for each place in it in its column "places".
// A click on the page opens it at its one place when closest says that this is the hit.
func hitRow(h foundPage, seen map[string]int, closest bool) plugin.Row {
	places := make([]plugin.Row, len(h.Sections))
	for i, sec := range h.Sections {
		places[i] = placeRow(h.Path, "", sec)
		places[i].Key = fmt.Sprint(i)
	}
	href := pageHref(h.Path, "")
	if closest && len(h.Sections) == 1 {
		href = pageHref(h.Path, h.Sections[0].Anchor)
	}
	key := h.Path
	if seen[h.Path]++; seen[h.Path] > 1 {
		key = fmt.Sprintf("%s %d", h.Path, seen[h.Path])
	}
	return plugin.Row{Key: key, Label: h.Title, Record: map[string]any{
		"title": plugin.Marked{Text: h.Title, Marks: h.Marks}, "where": strings.Trim(path.Clean("/"+h.Slug), "/"),
		"href": href, "places": places,
	}}
}

// placeRow is a place in a page: its headings, after the page's title where page has one,
// and the words around what was looked for.
func placeRow(file, page string, sec foundSection) plugin.Row {
	var trail []string
	for _, t := range append(append([]string{page}, sec.Trail...), sec.Title) {
		if t != "" && (len(trail) == 0 || trail[len(trail)-1] != t) {
			trail = append(trail, t)
		}
	}
	title := strings.Join(trail, " › ")
	return plugin.Row{Label: title, Record: map[string]any{"titled": title != "",
		"text": plugin.Marked{Text: sec.Excerpt, Marks: sec.Marks}, "quoted": sec.Excerpt != "", "href": pageHref(file, sec.Anchor)}}
}

func pageHref(file, anchor string) string {
	return (&url.URL{Path: "/" + file, Fragment: anchor}).String()
}

// writtenAnswer is an answer as the page shows it. Its rows are the places that it rests
// on or, when the pages do not say, what comes closest.
type writtenAnswer struct {
	Title   string `json:"title"`
	Text    string `json:"text"`
	Note    string `json:"note"`
	Sourced bool   `json:"sourced"`
	plugin.Rows
}

func answerRows(confidence, text string, sources []answerSource) writtenAnswer {
	out := writtenAnswer{Title: "Answer", Text: text}
	switch {
	case confidence == "none" || text == "":
		out.Title, out.Text = "The pages do not say", ""
		if sources = sources[:min(2, len(sources))]; len(sources) > 0 {
			out.Note = "These come closest:"
		}
	default:
		out.Note = "Written by a model from these places. Open them to be sure:"
		if confidence == "partial" {
			out.Note = "This may not be all of it. " + out.Note
		}
		sources = slices.DeleteFunc(slices.Clone(sources), func(a answerSource) bool { return !a.Cited })
	}
	out.Rows = plugin.Rows{Rows: []plugin.Row{}}
	for i, src := range sources {
		if len(src.Sections) == 0 {
			continue
		}
		row := placeRow(src.Path, src.Title, src.Sections[0])
		row.Key = fmt.Sprint(i)
		out.Rows.Rows = append(out.Rows.Rows, row)
	}
	out.Total = len(out.Rows.Rows)
	out.Sourced = out.Total > 0
	return out
}

// noteUnanswered keeps a question that the pages do not answer, for whoever writes them.
// The reader waits for nothing, so a failure is only logged.
func (s *server) noteUnanswered(ctx context.Context, question string) {
	body, err := json.Marshal(map[string]string{"kind": "unanswered", "query": question})
	if err == nil {
		_, err = s.searchFeedback(ctx, body)
	}
	if err != nil {
		log.Printf("wiki: a question without an answer was not noted: %v", err)
	}
}

// searchChoices are the guides to look in, and what the caller can use of the search.
type searchChoices struct {
	Smart   bool `json:"smart"`
	Answers bool `json:"answers"`
	List    bool `json:"list"`   // have a list of questions answered
	Report  bool `json:"report"` // say what is wrong with the results
	Guided  bool `json:"guided"` // there are guides to choose from
	plugin.Rows
}

func (s *server) searchChoices(ctx context.Context, lang string) (searchChoices, error) {
	out := searchChoices{Rows: plugin.Rows{Rows: []plugin.Row{}}}
	out.Smart, out.Answers, _ = s.searchCan(ctx)
	may := s.offered(ctx)
	out.List, out.Report = out.Answers && may.List, may.Report
	g, err := s.guideSetOf(ctx, "", lang)
	if err != nil {
		return out, err
	}
	for file := range g.guides {
		title, _, _ := g.own(file)
		out.Rows.Rows = append(out.Rows.Rows, plugin.Row{Key: file, Label: title})
	}
	slices.SortFunc(out.Rows.Rows, func(a, b plugin.Row) int {
		return strings.Compare(strings.ToLower(a.Label)+"\x00"+a.Key, strings.ToLower(b.Label)+"\x00"+b.Key)
	})
	if out.Guided = len(out.Rows.Rows) > 0; out.Guided {
		out.Rows.Rows = append(out.Rows.Rows, plugin.Row{Key: unlistedScope, Label: "Pages in no guide"})
	}
	out.Total = len(out.Rows.Rows)
	return out, nil
}

var errNoQuery = errors.New("wiki: query is required")
