package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"example.com/omni-plugin-wiki/internal/find"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// This file is the search of the published pages for a person at a screen
// (wiki.search.*). wiki.search, the model's tool, is in tools.go.
//
// Three ways to search. "smart" goes by meaning, through the search plugin and as the
// caller. "word" and "title" look through the pages this plugin serves, so they need no
// other plugin, and answer for exactly what is published now.
//
// All of them answer pages with the places in them, in plain text, with an anchor the
// page opens at.

const (
	searchSmartK = 10  // hits by meaning
	searchTitleK = 50  // pages by title
	searchPlaces = 500 // places by word, over all pages
	searchMost   = 1000
	excerptBytes = 240
	// searchTimeout is for one call to the search plugin. An answer takes it up to 55
	// seconds; everything else is refused by the server's own time long before.
	searchTimeout = 65 * time.Second
)

// searchScope says which pages a search is about: those a reader of Lang has, and of these
// the ones in Guides or, with Unlisted, in no guide. Neither is all of them.
type searchScope struct {
	Lang     string   `json:"lang"`
	Guides   []string `json:"guides"`   // paths of guide files
	Unlisted bool     `json:"unlisted"` // the pages that no guide has
	Exclude  []string `json:"exclude"`  // paths of pages to leave out
}

// foundSection is a place in a page. The title is empty for the text before the first
// heading; Marks are where the words are in Excerpt, from and to in bytes.
type foundSection struct {
	Title   string   `json:"title"`
	Trail   []string `json:"trail,omitempty"`
	Anchor  string   `json:"anchor,omitempty"`
	Excerpt string   `json:"excerpt"`
	Marks   [][2]int `json:"marks,omitempty"`
}

// foundPage is a page a search found. By meaning, each hit is one of its own, in order of
// rank, so a page can come more than once.
type foundPage struct {
	Path     string         `json:"path"`
	Slug     string         `json:"slug"`
	Title    string         `json:"title"`
	Marks    [][2]int       `json:"marks,omitempty"` // in Title
	Sections []foundSection `json:"sections,omitempty"`
}

// within is the served pages sc is about, by path.
//
// In a wiki with languages these are the pages of the language and of none, and the
// default language's where there is no translation: what the reader gets by following
// links. Pages hidden from the menu are in it, as search is how they are found.
//
// **Ensures:** every is true when nothing narrows sc, so that the search plugin need not
// be sent a list of all pages.
func (s *server) within(sc searchScope) (in []*wikitree.Page, every bool) {
	s.mu.RLock()
	pages, guides := s.pages, s.guides
	s.mu.RUnlock()
	l := languagesOf(s.scope)
	lang := pickLanguage(l, sc.Lang)
	has := hasPage(pages)
	for _, p := range pages {
		if len(l.Codes) > 0 {
			code := l.Of(has, p.Path)
			own := code == "" || strings.EqualFold(code, lang)
			if !own && !(strings.EqualFold(code, l.Codes[0]) && l.In(has, lang, p.Path) == "") {
				continue
			}
		}
		in = append(in, p)
	}
	if len(sc.Guides) > 0 || sc.Unlisted {
		listed, wanted := guidePages(l, lang, pages, guides, sc.Guides)
		in = slices.DeleteFunc(in, func(p *wikitree.Page) bool {
			return !wanted[p.Path] && !(sc.Unlisted && !listed[p.Path])
		})
	}
	in = slices.DeleteFunc(in, func(p *wikitree.Page) bool { return slices.Contains(sc.Exclude, p.Path) })
	slices.SortFunc(in, func(a, b *wikitree.Page) int { return strings.Compare(a.Path, b.Path) })
	return in, len(in) == len(pages)
}

// guidePages is the pages that the guides of a language have: all of them, and those of
// the ones that are wanted. A guide has its front page, its sections' pages and its pages.
func guidePages(l validate.Languages, lang string, pages map[string]*wikitree.Page, guides map[string]guideFile, want []string) (listed, wanted map[string]bool) {
	all := make([]string, 0, len(pages))
	for _, p := range pages {
		all = append(all, p.Path)
	}
	slices.Sort(all)
	read := func(file string) ([]byte, bool) { g, ok := guides[file]; return g.text, ok }
	listed, wanted = map[string]bool{}, map[string]bool{}
	for file := range guides {
		if folder, code := l.Folder(file); folder != "" && !strings.EqualFold(code, lang) {
			continue
		}
		g := guideAt(l, file, lang, all, read)
		in := []string{g.frontPage(file, all)}
		entries, _ := g.Resolve(g.lang, g.files)
		for _, e := range entries {
			for _, place := range []string{e.Place, e.Intro} {
				if place != "" {
					in = append(in, path.Join(g.root, place))
				}
			}
		}
		for _, p := range in {
			if p == "" {
				continue
			}
			listed[p] = true
			if slices.Contains(want, file) {
				wanted[p] = true
			}
		}
	}
	return listed, wanted
}

// searchQuery is wiki.search.query.
//
// **Ensures:** hits is a list, never null. total counts the pages found, also those left
// out for their number, and cut says that some were.
//
// With rows it is a part of the page search.glimmer.go: see searchRows.
func (s *server) searchQuery(ctx context.Context, body []byte) ([]byte, error) {
	var part searchPart
	if err := json.Unmarshal(body, &part); err != nil {
		return nil, err
	}
	if part.Rows != "" {
		out, err := s.searchRows(ctx, part)
		if err != nil {
			return nil, err
		}
		return json.Marshal(out)
	}
	var req struct {
		searchScope
		Query string `json:"query"`
		Mode  string `json:"mode"`
		K     int    `json:"k"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	var out struct {
		Hits  []foundPage `json:"hits"`
		Total int         `json:"total"`
		Cut   bool        `json:"cut,omitempty"`
	}
	var err error
	if out.Hits, out.Total, err = s.lookFor(ctx, req.Mode, req.Query, req.K, req.searchScope); err != nil {
		return nil, err
	}
	out.Cut = out.Total > len(out.Hits)
	if out.Hits == nil {
		out.Hits = []foundPage{}
	}
	return json.Marshal(out)
}

// lookFor looks for query in one mode, and answers how many pages were found, also
// those left out for their number. k is for the mode "smart".
func (s *server) lookFor(ctx context.Context, mode, query string, k int, sc searchScope) ([]foundPage, int, error) {
	query = strings.TrimSpace(query)
	switch {
	case query == "":
		return nil, 0, errNoQuery
	case len(query) > searchMost:
		return nil, 0, fmt.Errorf("wiki: the query is %d bytes, over the %d-byte limit", len(query), searchMost)
	case !s.isLoaded():
		return nil, 0, s.waitingErr()
	}
	switch mode {
	case "smart":
		hits, err := s.searchSmart(ctx, query, k, sc)
		return hits, len(hits), err
	case "word":
		pages, _ := s.within(sc)
		return byWord(pages, query)
	case "title":
		pages, _ := s.within(sc)
		return byTitle(pages, query)
	}
	return nil, 0, fmt.Errorf("wiki: unknown mode %q (smart, word or title)", mode)
}

// byWord is the pages whose text has the term, with the sections it is in. Those with it
// in the title come first, then all go by path.
func byWord(pages []*wikitree.Page, query string) ([]foundPage, int, error) {
	term, err := find.NewTerm(query)
	if err != nil {
		return nil, 0, fmt.Errorf("wiki: %w", err)
	}
	var out []foundPage
	total := 0
	for _, p := range pages {
		title, text := p.DisplayTitle(), string(p.Text())
		marks := term.Marks(title)
		if len(marks) == 0 && !term.In(text) {
			continue
		}
		hit := foundPage{Path: p.Path, Slug: p.Slug, Title: title, Marks: marks}
		for _, sec := range sectionsOf(p) {
			if f, ok := wordIn(sec, term); ok {
				hit.Sections = append(hit.Sections, f)
			}
		}
		out = append(out, hit)
	}
	slices.SortStableFunc(out, func(a, b foundPage) int { return cmp.Compare(min(1, len(b.Marks)), min(1, len(a.Marks))) })
	total = len(out)
	places := 0
	for i, p := range out {
		if places += max(1, len(p.Sections)); places > searchPlaces {
			return out[:max(1, i)], total, nil
		}
	}
	return out, total, nil
}

// wordIn is the first line of a section with the term in it, as it reads. A term that is
// only in what a reader does not see, such as a link's address, shows the line as it is
// written.
func wordIn(sec find.Section, term find.Term) (foundSection, bool) {
	f := foundSection{Title: sec.Title, Trail: sec.Trail, Anchor: sec.ID}
	written := ""
	for _, line := range sec.Lines {
		if plain := find.Plain(line); term.In(plain) {
			f.Excerpt, f.Marks = term.Excerpt(plain, excerptBytes)
			return f, true
		}
		if written == "" && term.In(line) {
			written = strings.TrimSpace(line)
		}
	}
	if written != "" {
		f.Excerpt, f.Marks = term.Excerpt(written, excerptBytes)
		return f, true
	}
	return f, term.In(sec.Title)
}

// byTitle is the pages with the query in their title or, after those, in their path, in
// any case and inside words too.
func byTitle(pages []*wikitree.Page, query string) ([]foundPage, int, error) {
	term, err := find.NewTerm("*" + query + "*")
	if err != nil {
		return nil, 0, fmt.Errorf("wiki: %w", err)
	}
	var titles, paths []foundPage
	for _, p := range pages {
		hit := foundPage{Path: p.Path, Slug: p.Slug, Title: p.DisplayTitle()}
		if hit.Marks = term.Marks(hit.Title); len(hit.Marks) > 0 {
			titles = append(titles, hit)
		} else if term.In(p.Path) {
			paths = append(paths, hit)
		}
	}
	out := append(titles, paths...)
	return out[:min(len(out), searchTitleK)], len(out), nil
}

// asCaller is the context and the token for a request to the search plugin on the
// caller's behalf.
//
// **invariant:** never the plugin's own key, which sees every group's documents.
func (s *server) asCaller(ctx context.Context) (context.Context, string, error) {
	if s.searchClient == nil {
		return nil, "", errors.New(`wiki: search by meaning is not configured (WIKI_SEARCH_REPO_ID is "-")`)
	}
	caller, err := plugin.AsCaller(ctx)
	if err != nil {
		return nil, "", plugin.Refusef(plugin.CodeNotAllowed, "wiki: search answers only a request with a caller token")
	}
	if s.callerBearer == nil {
		return nil, "", errors.New("wiki: search has no bearer for the caller's request")
	}
	return caller, s.callerBearer(caller), nil
}

// inIndex is the part of a request to the search plugin that keeps it to sc.
func (s *server) inIndex(sc searchScope) map[string]any {
	req := map[string]any{"allowed_repos": []string{s.searchClient.repoID}}
	if pages, every := s.within(sc); !every {
		docs := make([]string, len(pages))
		for i, p := range pages {
			docs[i] = p.Slug
		}
		req["docs"] = docs
	}
	return req
}

// indexHit is a passage as the search plugin answers it.
type indexHit struct {
	DocID        string `json:"doc_id"`
	SectionTitle string `json:"section_title"`
	StartLine    int    `json:"start_line"`
	Excerpt      string `json:"excerpt"`
	Parts        []int  `json:"parts"`
}

// located is the hit in the page it was found in: false when the page is gone meanwhile.
func (s *server) located(h indexHit, words find.Term) (foundPage, bool) {
	s.mu.RLock()
	p := s.pages[h.DocID]
	s.mu.RUnlock()
	if p == nil {
		return foundPage{}, false
	}
	var at find.Section
	// The index can be a moment behind the page, so a heading of the same name counts for
	// more than the line.
	want := find.Plain(h.SectionTitle)
	for _, sec := range sectionsOf(p) {
		if sec.Line <= max(1, h.StartLine) || at.Title != want && sec.Title == want {
			at = sec
		}
	}
	f := foundSection{Title: at.Title, Trail: at.Trail, Anchor: at.ID}
	var text []string
	for _, line := range strings.Split(h.Excerpt, "\n") {
		if line = find.Plain(line); line != "" {
			text = append(text, line)
		}
	}
	f.Excerpt, f.Marks = words.Excerpt(strings.Join(text, " "), excerptBytes)
	return foundPage{Path: p.Path, Slug: p.Slug, Title: p.DisplayTitle(), Sections: []foundSection{f}}, true
}

func (s *server) searchSmart(ctx context.Context, query string, k int, sc searchScope) ([]foundPage, error) {
	ctx, bearer, err := s.asCaller(ctx)
	if err != nil {
		return nil, err
	}
	if k <= 0 {
		k = searchSmartK
	}
	req := s.inIndex(sc)
	req["query"], req["k"], req["mode"] = query, min(k, 20), "hybrid"
	req["include"] = map[string]any{"results": true, "content": "full"}
	var resp struct {
		Results []indexHit `json:"results"`
	}
	if err := s.searchClient.callWith(ctx, bearer, "search.query", req, &resp); err != nil {
		return nil, err
	}
	words := find.Words(query)
	var out []foundPage
	for _, h := range resp.Results {
		if p, ok := s.located(h, words); ok {
			out = append(out, p)
		}
	}
	return out, nil
}

// answerPart is one question that was asked within the question.
type answerPart struct {
	Question string `json:"question"`
	Answered bool   `json:"answered"`
	Text     string `json:"text,omitempty"`
	Sources  []int  `json:"sources,omitempty"`
}

// answerSource is a passage an answer could rest on. Cited says that it does, and Parts
// are the questions that found it, from 1, with 0 for the whole question.
type answerSource struct {
	foundPage
	Cited bool  `json:"cited"`
	Parts []int `json:"parts"`
}

// searchAnswer is wiki.search.answer: the search plugin's search.answer over this wiki's
// pages. Sources are numbered from 1.
func (s *server) searchAnswer(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		searchScope
		Question     string `json:"question"`
		Style        string `json:"style"`
		Instructions string `json:"instructions"`
		Split        bool   `json:"split"`
		// Rows has the answer be the one of the page search.glimmer.go, whose choice of
		// where to look is In.
		Rows bool     `json:"rows"`
		In   []string `json:"in"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if req.Rows {
		req.searchScope = scopeOf(req.In, req.Lang)
	}
	asker := ctx
	if !s.isLoaded() {
		return nil, s.waitingErr()
	}
	ctx, bearer, err := s.asCaller(ctx)
	if err != nil {
		return nil, err
	}
	ask := s.inIndex(req.searchScope)
	ask["question"], ask["style"], ask["instructions"], ask["split"] = req.Question, req.Style, req.Instructions, req.Split
	var resp struct {
		Confidence string       `json:"confidence"`
		Text       string       `json:"text"`
		Sources    []int        `json:"sources"`
		Parts      []answerPart `json:"parts"`
		Passages   []indexHit   `json:"passages"`
	}
	if err := s.searchClient.callWith(ctx, bearer, "search.answer", ask, &resp); err != nil {
		return nil, err
	}

	words := find.Words(req.Question)
	sources := []answerSource{}
	number := map[int]int{} // of a passage, to its source's
	for i, h := range resp.Passages {
		if p, ok := s.located(h, words); ok {
			sources = append(sources, answerSource{foundPage: p, Cited: slices.Contains(resp.Sources, i+1), Parts: h.Parts})
			number[i+1] = len(sources)
		}
	}
	for i, part := range resp.Parts {
		var to []int
		for _, n := range part.Sources {
			if number[n] > 0 {
				to = append(to, number[n])
			}
		}
		resp.Parts[i].Sources = to
	}
	if req.Rows {
		if resp.Confidence == "none" && s.offered(asker).Report {
			s.noteUnanswered(asker, req.Question)
		}
		return json.Marshal(answerRows(resp.Confidence, resp.Text, sources))
	}
	return json.Marshal(struct {
		Confidence string         `json:"confidence"`
		Text       string         `json:"text,omitempty"`
		Parts      []answerPart   `json:"parts,omitempty"`
		Sources    []answerSource `json:"sources"`
	}{resp.Confidence, resp.Text, resp.Parts, sources})
}

// searchOptions is wiki.search.options: what the caller can use of the search, and the
// texts and limits for writing how answers are to be. It does not fail over the search
// plugin: without it, or a grant on it, both are false. With rows it answers the page
// search.glimmer.go.
func (s *server) searchOptions(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Rows bool   `json:"rows"`
		Lang string `json:"lang"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
	}
	if req.Rows {
		out, err := s.searchChoices(ctx, req.Lang)
		if err != nil {
			return nil, err
		}
		return json.Marshal(out)
	}
	var out struct {
		Smart   bool `json:"smart"`   // by meaning
		Answers bool `json:"answers"` // by a model
		answerRules
	}
	out.Smart, out.Answers, out.answerRules = s.searchCan(ctx)
	return json.Marshal(out)
}

// searchCan is what the caller can use of the search plugin: the search by meaning, and
// answers, with the rules for those.
func (s *server) searchCan(ctx context.Context) (smart, answers bool, how answerRules) {
	asked, bearer, err := s.asCaller(ctx)
	if err != nil {
		return false, false, how
	}
	smart = s.searchClient.callWith(asked, bearer, "search.repo.list", map[string]any{}, nil) == nil
	answers, how = s.mayAnswer(ctx)
	return smart, answers, how
}

// mayAnswer is the half of searchCan about answers.
func (s *server) mayAnswer(ctx context.Context) (bool, answerRules) {
	ctx, bearer, err := s.asCaller(ctx)
	if err != nil {
		return false, answerRules{}
	}
	var rules struct {
		Available bool `json:"available"`
		answerRules
	}
	if s.searchClient.callWith(ctx, bearer, "search.answer.rules", map[string]any{}, &rules) != nil {
		return false, answerRules{}
	}
	return rules.Available, rules.answerRules
}

type answerRules struct {
	DefaultStyle         string `json:"default_style,omitempty"`
	Rules                string `json:"rules,omitempty"`
	MaxQuestionBytes     int    `json:"max_question_bytes,omitempty"`
	MaxStyleBytes        int    `json:"max_style_bytes,omitempty"`
	MaxInstructionsBytes int    `json:"max_instructions_bytes,omitempty"`
}
