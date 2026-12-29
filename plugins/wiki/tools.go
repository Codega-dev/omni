package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// Model-facing tools for the wiki plugin. Those that read pages wrap the in-memory page
// set (the default branch only) and return plain text a model can read; the others
// (tools_read.go, tools_drafts.go, addition.go) answer JSON.
// Visibility and access are unchanged: every call still goes through the
// plugin's handler gate, and hidden pages stay readable by link.

const wikiFindPagesDescription = `Find wiki pages whose title or slug contains the query (case-insensitive). Title matches are listed first, then slug-only matches, each group sorted by slug; hidden pages are left out. Decks of slides are pages too, with a slug that ends in .ss. Use it to locate a page before reading it with wiki_get_page. Returns plain text, one line per page, with the page link in the form /<slug> and the file path. Read-only.`

const wikiFindPagesSchema = `{"type":"object","properties":{` +
	`"query":{"type":"string","description":"substring to match against page titles and slugs (case-insensitive)"},` +
	`"k":{"type":"integer","description":"maximum number of pages to return; default 10, at most 25"}}` +
	`,"required":["query"]}`

const wikiGetPageDescription = `Read one wiki page from the default branch. The slug may be copied from a page link: spaces, a #fragment, a leading /, a trailing / and a trailing .md are stripped. A folder link (for example "setup") reads setup/_index. Returns the title, a Page link in the form /<slug>, and the page body as stored; a deck of slides (slug ending in .ss) is SlideScript, its slides parted by --- lines. Hidden pages are readable. With source true it answers the file as it is stored instead, front matter included, with its path, as JSON: that is what to change and give to wiki_save_page. Read-only.`

const wikiGetPageSchema = `{"type":"object","properties":{` +
	`"slug":{"type":"string","description":"page slug or a link copied from the app, e.g. /setup/install/"},` +
	`"path":{"type":"string","description":"page file path, e.g. setup/install.md or talks/tour.ss"},` +
	`"draft":{"type":"string","description":"the page as it is in this draft; the answer is then as with source"},` +
	`"source":{"type":"boolean","description":"true answers the whole file, to edit it"}}` +
	`}`

const wikiSearchDescription = `Search the wiki pages this group indexes, as the person asking. Runs the search plugin's hybrid retrieval over the wiki repository only — the caller needs their own grant to invoke search.query, and the call is refused without a caller token. Returns the hits in rank order, each with its breadcrumb, excerpt and page link, then a wiki_get_page pointer for the top hit, then the search plugin's own Sources list. Read-only.`

const wikiSearchSchema = `{"type":"object","properties":{` +
	`"query":{"type":"string","description":"what to look for"},` +
	`"k":{"type":"integer","description":"maximum number of hits; default 8, at most 20"},` +
	`"mode":{"type":"string","description":"hybrid (default), semantic, text or filename"}}` +
	`,"required":["query"]}`

// wikiTool is a model-facing tool and the method that answers it.
type wikiTool struct {
	plugin.ToolSpec
	fn func(*server, context.Context, []byte) ([]byte, error)
}

// wikiTools are the model-facing tools this plugin advertises, the only list of them.
var wikiTools = []wikiTool{
	readTool("wiki.find_pages", wikiFindPagesDescription, wikiFindPagesSchema, (*server).findPagesTool),
	readTool("wiki.get_page", wikiGetPageDescription, wikiGetPageSchema, (*server).getPageTool),
	readTool("wiki.search", wikiSearchDescription, wikiSearchSchema, (*server).searchTool),
	readTool("wiki.grep", wikiGrepDescription, wikiGrepSchema, (*server).grepTool),
	readTool("wiki.get_history", wikiGetHistoryDescription, wikiGetHistorySchema, (*server).getHistoryTool),
	readTool("wiki.list_drafts", wikiListDraftsDescription, wikiListDraftsSchema, (*server).listDraftsTool),
	readTool("wiki.get_draft", wikiGetDraftDescription, wikiGetDraftSchema, (*server).getDraftTool),
	writeTool("wiki.save_page", wikiSavePageDescription, wikiSavePageSchema, (*server).savePageTool),
	readTool("wiki.plan_addition", wikiPlanAdditionDescription, wikiPlanAdditionSchema, (*server).planAdditionTool),
	writeTool("wiki.apply_addition", wikiApplyAdditionDescription, wikiApplyAdditionSchema, (*server).applyAdditionTool),
	readTool("wiki.extract_additions", wikiExtractAdditionsDescription, wikiExtractAdditionsSchema, (*server).extractAdditionsTool),
	writeTool("wiki.apply_additions", wikiApplyAdditionsDescription, wikiApplyAdditionsSchema, (*server).applyAdditionsTool),
	readTool("wiki.check_coverage", wikiCheckCoverageDescription, wikiCheckCoverageSchema, (*server).checkCoverageTool),
	readTool(checkTextTool, wikiCheckTextDescription, wikiCheckTextSchema, (*server).checkText),
}

func readTool(name, description, schema string, fn func(*server, context.Context, []byte) ([]byte, error)) wikiTool {
	t := writeTool(name, description, schema, fn)
	t.ReadOnly = true
	return t
}

func writeTool(name, description, schema string, fn func(*server, context.Context, []byte) ([]byte, error)) wikiTool {
	return wikiTool{plugin.ToolSpec{Name: name, Description: description, InputSchema: json.RawMessage(schema)}, fn}
}

// wikiToolSpecs are the tools without what answers them.
func wikiToolSpecs() []plugin.ToolSpec {
	out := make([]plugin.ToolSpec, len(wikiTools))
	for i, t := range wikiTools {
		out[i] = t.ToolSpec
	}
	return out
}

// registerWikiTools advertises the model-facing text tools.
func registerWikiTools(p toolRegistrar, s *server) {
	for _, t := range wikiTools {
		register := p.Tool
		if t.ReadOnly {
			register = p.ToolReadOnly
		}
		register(t.Name, t.Description, t.InputSchema, func(ctx context.Context, body []byte) ([]byte, error) { return t.fn(s, ctx, body) })
	}
}

// findPagesTool implements wiki.find_pages.
func (s *server) findPagesTool(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Query string `json:"query"`
		K     int    `json:"k"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Query) == "" {
		return nil, errors.New("query is required")
	}
	if !s.isLoaded() {
		return nil, s.waitingErr()
	}
	q := strings.ToLower(strings.TrimSpace(req.Query))
	k := req.K
	if k <= 0 {
		k = 10
	}
	if k > 25 {
		k = 25
	}

	s.mu.RLock()
	pages := make([]*wikitree.Page, 0, len(s.pages))
	for _, p := range s.pages {
		pages = append(pages, p)
	}
	s.mu.RUnlock()

	var titleGroup, slugGroup []*wikitree.Page
	for _, p := range pages {
		if p.Meta.Hidden {
			continue
		}
		titleMatch := strings.Contains(strings.ToLower(p.Meta.Title), q)
		slugMatch := strings.Contains(strings.ToLower(p.Slug), q)
		if !titleMatch && !slugMatch {
			continue
		}
		if titleMatch {
			titleGroup = append(titleGroup, p)
		} else {
			slugGroup = append(slugGroup, p)
		}
	}
	sort.Slice(titleGroup, func(i, j int) bool { return titleGroup[i].Slug < titleGroup[j].Slug })
	sort.Slice(slugGroup, func(i, j int) bool { return slugGroup[i].Slug < slugGroup[j].Slug })

	ordered := append(titleGroup, slugGroup...)
	if len(ordered) > k {
		ordered = ordered[:k]
	}

	if len(ordered) == 0 {
		return []byte(fmt.Sprintf("No wiki page title or path matches %q.", strings.TrimSpace(req.Query))), nil
	}

	lines := make([]string, 0, len(ordered))
	for i, p := range ordered {
		title := p.Meta.Title
		if strings.TrimSpace(title) == "" {
			title = p.Slug
		}
		lines = append(lines, fmt.Sprintf("%d. [%s](%s) — `%s`", i+1, title, s.pageLink(p.Slug), p.Path))
	}
	return []byte(strings.Join(lines, "\n")), nil
}

// getPageTool implements wiki.get_page.
func (s *server) getPageTool(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug   string `json:"slug"`
		Path   string `json:"path"`
		Draft  string `json:"draft"`
		Source bool   `json:"source"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if draft := strings.TrimSpace(req.Draft); req.Source || draft != "" {
		return s.pageSource(ctx, draft, cmp.Or(strings.TrimSpace(req.Path), req.Slug))
	}
	if !s.isLoaded() {
		return nil, s.waitingErr()
	}
	slug := normaliseWikiLink(req.Slug)
	path := strings.TrimSpace(req.Path)
	path, err := resolvePagePath(slug, path)
	if err != nil {
		return nil, err
	}
	requested := strings.TrimSuffix(path, ".md")

	s.mu.RLock()
	pages := s.pages
	s.mu.RUnlock()
	p := pages[requested]
	if p == nil {
		// As a link from the root: a folder's page, or one named without its
		// language.
		if file, _, err := s.linkedPage(ctx, "", "", "/"+url.PathEscape(requested)); err == nil && file != "" {
			p = pages[strings.TrimSuffix(file, ".md")]
		}
	}
	if p == nil {
		return nil, pageNotFound("wiki: page not found: %s", requested)
	}

	title := p.Meta.Title
	bodyText := string(p.Body)
	out := "# " + title + "\n\n" + "Page link: [" + title + "](" + s.pageLink(p.Slug) + ")\n\n" + bodyText
	return []byte(out), nil
}

// searchTool implements wiki.search: the search plugin's retrieval over the
// wiki repository alone, run as the caller.
//
// **invariant:** the request carries the caller's delegated token and nothing
// else — a search never falls back to the plugin's own key, which sees every
// group. A request with no caller token is refused before anything is sent.
func (s *server) searchTool(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Query string `json:"query"`
		K     int    `json:"k"`
		Mode  string `json:"mode"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, errors.New("query is required")
	}
	mode := strings.TrimSpace(req.Mode)
	if mode == "" {
		mode = "hybrid"
	}
	switch mode {
	case "hybrid", "semantic", "text", "filename":
	default:
		return nil, fmt.Errorf("wiki: unknown mode %q (hybrid, semantic, text or filename)", mode)
	}
	if s.searchClient == nil {
		return nil, errors.New(`wiki: search is not configured (WIKI_SEARCH_REPO_ID is "-")`)
	}
	callerCtx, err := plugin.AsCaller(ctx)
	if err != nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "wiki: wiki.search answers only a request with a caller token")
	}
	if s.callerBearer == nil {
		return nil, errors.New("wiki: search has no bearer for the caller's request")
	}

	k := req.K
	if k <= 0 {
		k = 8
	}
	if k > 20 {
		k = 20
	}

	var resp struct {
		Results []struct {
			SectionTitle string `json:"section_title"`
			Breadcrumb   string `json:"breadcrumb"`
			Excerpt      string `json:"excerpt"`
			Path         string `json:"path"`
			URL          string `json:"url"`
			Rank         int    `json:"rank"`
		} `json:"results"`
		ResultsGLFM string `json:"results_glfm"`
	}
	err = s.searchClient.query(callerCtx, s.callerBearer(callerCtx), map[string]any{
		"query": query,
		"k":     k,
		"mode":  mode,
		// The wiki repository only: the caller need not know its id, and no
		// other group's documents are searched.
		"allowed_repos": []string{s.searchClient.repoID},
		"include":       map[string]any{"results": true, "glfm": true, "content": "excerpt"},
	}, &resp)
	if err != nil {
		return nil, err
	}

	if len(resp.Results) == 0 {
		return []byte(fmt.Sprintf("No wiki page matches %q.", query)), nil
	}

	var sb strings.Builder
	for _, r := range resp.Results {
		label := r.Breadcrumb
		if strings.TrimSpace(label) == "" {
			label = r.SectionTitle
		}
		if strings.TrimSpace(label) == "" {
			label = r.Path
		}
		fmt.Fprintf(&sb, "### %d. %s\n", r.Rank, label)
		fmt.Fprintf(&sb, "Page link: [%s](%s)\n\n", label, r.URL)
		sb.WriteString(strings.TrimSpace(r.Excerpt))
		sb.WriteString("\n\n")
	}
	where := ""
	if s.repo != "" {
		where = fmt.Sprintf(`"repo": %q, `, s.repo)
	}
	fmt.Fprintf(&sb, "Read a whole page with wiki_get_page {%s\"slug\": \"%s\"}.\n\n", where, resp.Results[0].Path)
	// The search plugin's own sources list is the last thing in the text: it
	// is what the consumer renders, so it is passed through untouched.
	sb.WriteString(resp.ResultsGLFM)
	return []byte(sb.String()), nil
}

// normaliseWikiLink strips the decorations a model copies from a page link.
func normaliseWikiLink(v string) string {
	v = strings.TrimSpace(v)
	if i := strings.IndexByte(v, '#'); i >= 0 {
		v = v[:i]
	}
	v = strings.TrimPrefix(v, "/")
	v = strings.TrimSuffix(v, "/")
	v = strings.TrimSuffix(v, ".md")
	return strings.TrimSpace(v)
}
