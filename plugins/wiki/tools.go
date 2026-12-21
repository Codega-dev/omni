package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// Model-facing text tools for the wiki plugin. They wrap the in-memory page
// set (the default branch only) and return plain text a model can read.
// Visibility and access are unchanged: every call still goes through the
// plugin's handler gate, and hidden pages stay readable by link.

const wikiFindPagesDescription = `Find wiki pages whose title or slug contains the query (case-insensitive). Title matches are listed first, then slug-only matches, each group sorted by slug; hidden pages are left out. Use it to locate a page before reading it with wiki_get_page. Returns plain text, one line per page, with the page link in the form /<slug> and the file path. Read-only.`

const wikiFindPagesSchema = `{"type":"object","properties":{` +
	`"query":{"type":"string","description":"substring to match against page titles and slugs (case-insensitive)"},` +
	`"k":{"type":"integer","description":"maximum number of pages to return; default 10, at most 25"}}` +
	`,"required":["query"]}`

const wikiGetPageDescription = `Read one wiki page from the default branch. The slug may be copied from a page link: spaces, a #fragment, a leading /, a trailing / and a trailing .md are stripped. A folder link (for example "setup") reads setup/_index. Returns the title, a Page link in the form /<slug>, and the page body as stored. Hidden pages are readable. Read-only.`

const wikiGetPageSchema = `{"type":"object","properties":{` +
	`"slug":{"type":"string","description":"page slug or a link copied from the app, e.g. /setup/install/"},` +
	`"path":{"type":"string","description":"page file path, e.g. setup/install.md"}}` +
	`}`

// wikiToolSpecs reports the model-facing tools this plugin advertises.
// Single source for the registration test: registerWikiTools registers
// exactly these names with p.ToolReadOnly.
func wikiToolSpecs() []plugin.ToolSpec {
	return []plugin.ToolSpec{
		{Name: "wiki.find_pages", Description: wikiFindPagesDescription, InputSchema: json.RawMessage(wikiFindPagesSchema), ReadOnly: true},
		{Name: "wiki.get_page", Description: wikiGetPageDescription, InputSchema: json.RawMessage(wikiGetPageSchema), ReadOnly: true},
	}
}

// registerWikiTools advertises the model-facing text tools.
func registerWikiTools(p *plugin.Plugin, s *server) {
	p.ToolReadOnly("wiki.find_pages", wikiFindPagesDescription, json.RawMessage(wikiFindPagesSchema), s.findPagesTool)
	p.ToolReadOnly("wiki.get_page", wikiGetPageDescription, json.RawMessage(wikiGetPageSchema), s.getPageTool)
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
		lines = append(lines, fmt.Sprintf("%d. [%s](/%s) — `%s`", i+1, title, p.Slug, p.Path))
	}
	return []byte(strings.Join(lines, "\n")), nil
}

// getPageTool implements wiki.get_page.
func (s *server) getPageTool(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug string `json:"slug"`
		Path string `json:"path"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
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
	p := s.pages[requested]
	s.mu.RUnlock()

	if p == nil {
		folderKey := requested + "/_index"
		s.mu.RLock()
		p = s.pages[folderKey]
		s.mu.RUnlock()
		if p != nil {
			requested = folderKey
		}
	}
	if p == nil {
		return nil, fmt.Errorf("wiki: page not found: %s", requested)
	}

	title := p.Meta.Title
	bodyText := string(p.Body)
	out := "# " + title + "\n\n" + "Page link: [" + title + "](/" + p.Slug + ")\n\n" + bodyText
	return []byte(out), nil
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
