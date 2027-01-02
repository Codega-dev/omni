package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"example.com/omni-plugin-wiki/internal/addition"
	"example.com/omni-plugin-wiki/internal/frontmatter"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// Tools that read: the exact words of the pages, a page as it is stored, and what
// happened to it.

const wikiGrepDescription = `Search the published wiki pages for an exact text and get every line that has it. Use it for identifiers, settings, file names, addresses and error messages, where the precise characters matter; use wiki_search for a question or a topic. The text is matched whatever its case, as whole words; put a * at its start or end to match part of a word. Returns JSON: hits, each with the page's path, title and link, the line number and the line. Read-only.`

const wikiGrepSchema = `{"type":"object","properties":{` +
	`"query":{"type":"string","description":"the literal text to look for; no regular expressions. *text* also matches inside words"},` +
	`"folder":{"type":"string","description":"only pages in this folder, e.g. guides/setup"},` +
	`"k":{"type":"integer","description":"maximum number of lines; default 50, at most 200"}}` +
	`,"required":["query"]}`

const wikiGetHistoryDescription = `Show what happened to one wiki page: its commits, newest first, each with the diff it made. Use it to see who changed a page, when and what exactly, or how a draft came to be. Takes the path or link that wiki_search, wiki_grep and wiki_get_page answer. Returns JSON. Read-only.`

const wikiGetHistorySchema = `{"type":"object","properties":{` +
	`"path":{"type":"string","description":"the page's file path, e.g. setup/install.md, or its link"},` +
	`"draft":{"type":"string","description":"the page in this draft instead of the published one"},` +
	`"limit":{"type":"integer","description":"maximum number of commits; default 10, at most 25"}}` +
	`,"required":["path"]}`

const (
	grepDefault, grepMax = 50, 200
	// grepLine is how many characters of a line a hit shows.
	grepLine                          = 300
	getHistoryDefault, getHistoryMost = 10, 25
)

// grepHit is a line that has the text. Line counts from 1 in the page's file.
type grepHit struct {
	Path  string `json:"path"`
	Title string `json:"title"`
	Link  string `json:"link"`
	Line  int    `json:"line"`
	Text  string `json:"text"`
}

// grepTool is wiki.grep: the lines of the served pages, front matter included, that
// have a text (addition.Word).
//
// **Ensures:** the hits are in the order of the paths and lines, hidden pages
// included, as they are readable; truncated says there are more.
func (s *server) grepTool(_ context.Context, body []byte) ([]byte, error) {
	var req struct {
		Query  string `json:"query"`
		Folder string `json:"folder"`
		K      int    `json:"k"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	query := strings.TrimSpace(req.Query)
	if strings.Trim(query, "* ") == "" {
		return nil, errors.New("wiki: query is required")
	}
	if !s.isLoaded() {
		return nil, s.waitingErr()
	}
	k := grepDefault
	if req.K > 0 {
		k = min(req.K, grepMax)
	}
	folder := normaliseWikiLink(req.Folder)
	word := addition.Word(query)
	out := struct {
		Hits      []grepHit `json:"hits"`
		Truncated bool      `json:"truncated,omitempty"`
	}{Hits: []grepHit{}}
pages:
	for _, p := range s.pagesByPath() {
		if folder != "" && !strings.HasPrefix(p.Path, folder+"/") {
			continue
		}
		text := p.Front + string(p.Body)
		if !word.MatchString(text) {
			continue
		}
		for i, line := range strings.Split(text, "\n") {
			at := word.FindStringIndex(line)
			if at == nil {
				continue
			}
			if len(out.Hits) == k {
				out.Truncated = true
				break pages
			}
			out.Hits = append(out.Hits, grepHit{p.Path, p.DisplayTitle(), s.pageLink(p.Slug), i + 1, around(strings.TrimRight(line, "\r"), at[0])})
		}
	}
	return json.Marshal(out)
}

// around is the part of line, at most grepLine characters, that shows what is at at.
func around(line string, at int) string {
	if utf8.RuneCountInString(line) <= grepLine {
		return strings.TrimSpace(line)
	}
	r := []rune(line)
	from := max(0, utf8.RuneCountInString(line[:min(at, len(line))])-grepLine/3)
	to := min(len(r), from+grepLine)
	out := strings.TrimSpace(string(r[from:to]))
	if from > 0 {
		out = "…" + out
	}
	if to < len(r) {
		out += "…"
	}
	return out
}

// pagesByPath are the served pages in the order of their paths.
func (s *server) pagesByPath() []*wikitree.Page {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*wikitree.Page, 0, len(s.pages))
	for _, p := range s.pages {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b *wikitree.Page) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// pageFile is the file of the page a tool's caller names: by its path, or by a link
// copied from anywhere in the app, a folder's included. draft is "" for the
// published pages.
//
// **On a page that is not there:** NOT_FOUND.
func (s *server) pageFile(ctx context.Context, draft, named string) (string, error) {
	link := normaliseWikiLink(named)
	if link == "" {
		return "", errors.New("wiki: path is required")
	}
	if s.repo != "" {
		link = strings.TrimPrefix(link, s.repo+"/")
	}
	if err := checkRelPath(link + ".md"); err != nil {
		return "", err
	}
	file, away, err := s.linkedPage(ctx, draft, "", "/"+(&url.URL{Path: link}).EscapedPath())
	if away != "" {
		return "", pageNotFound("wiki: %q has moved to %s in the app, out of these pages", named, away)
	}
	if err != nil {
		var refused *plugin.CodedError
		if errors.As(err, &refused) && refused.Code == plugin.CodeNotFound {
			where := ""
			if draft != "" {
				where = " in draft " + draft
			}
			return "", pageNotFound("wiki: there is no page %q%s: take the path or the link from wiki_search, wiki_grep or wiki_find_pages", named, where)
		}
		return "", err
	}
	return file, nil
}

// pageSource answers wiki.get_page with source: the file as it is stored.
func (s *server) pageSource(ctx context.Context, draft, named string) ([]byte, error) {
	file, err := s.pageFile(ctx, draft, named)
	if err != nil {
		return nil, err
	}
	store := s.src
	if draft != "" {
		if store, err = s.draftSource(draft); err != nil {
			return nil, err
		}
	}
	raw, err := store.Read(ctx, file)
	if err != nil {
		return nil, fmt.Errorf("wiki: read %s: %w", file, err)
	}
	return json.Marshal(struct {
		Path  string `json:"path"`
		Link  string `json:"link"`
		Draft string `json:"draft,omitempty"`
		// FrontMatter says whether the source starts with a block of it.
		FrontMatter bool   `json:"front_matter"`
		Source      string `json:"source"`
	}{file, s.pageLink(strings.TrimSuffix(file, ".md")), draft, hasFrontMatter(raw), string(raw)})
}

func hasFrontMatter(raw []byte) bool {
	_, ok := frontmatter.Split(raw)
	return ok
}

// getHistoryTool is wiki.get_history: wiki.history for a page named as an agent has
// it, without what only a person's view of it shows.
func (s *server) getHistoryTool(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Path  string `json:"path"`
		Draft string `json:"draft"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	req.Draft = strings.TrimSpace(req.Draft)
	limit := getHistoryDefault
	if req.Limit > 0 {
		limit = min(req.Limit, getHistoryMost)
	}
	file, err := s.pageFile(ctx, req.Draft, req.Path)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(map[string]any{"path": file, "draft": req.Draft})
	if err != nil {
		return nil, err
	}
	if raw, err = s.history(ctx, raw); err != nil {
		return nil, err
	}
	type entry struct {
		Sha     string `json:"sha"`
		Date    string `json:"date"`
		Author  string `json:"author"`
		Message string `json:"message"`
		Diff    string `json:"diff"`
	}
	var got struct {
		History []entry `json:"history"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Path      string  `json:"path"`
		Link      string  `json:"link"`
		Draft     string  `json:"draft,omitempty"`
		History   []entry `json:"history"`
		Truncated bool    `json:"truncated,omitempty"`
	}{file, s.pageLink(strings.TrimSuffix(file, ".md")), req.Draft, append([]entry{}, got.History[:min(limit, len(got.History))]...), len(got.History) > limit})
}
