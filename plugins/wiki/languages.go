package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

// This file is what a client is told about a wiki with a folder per language
// (WIKI_LANGUAGE_FOLDERS): the menu of one language, and the languages of a page.

// wikiLanguage is one language of the wiki: its folder's name, its name in the
// language itself, and the folder's path.
type wikiLanguage struct {
	Code   string `json:"code"`
	Name   string `json:"name"`
	Folder string `json:"folder"`
}

// wikiLanguages lists the languages of l, the default first. The region is named only
// where two languages would have one name: "English", but "English (United States)"
// beside "English (United Kingdom)".
func wikiLanguages(l validate.Languages) []wikiLanguage {
	base := func(code string) (language.Tag, string) {
		tag, err := language.Parse(strings.ReplaceAll(code, "_", "-"))
		if err != nil {
			return tag, code
		}
		b, _ := tag.Base()
		script, _ := tag.Script() // zh-Hans and zh-Hant are not one language to a reader
		name := display.Self.Name(language.Make(b.String()))
		if b.String() == "zh" {
			if t, err := language.Compose(b, script); err == nil {
				name = display.Self.Name(t)
			}
		}
		if name == "" {
			return tag, code
		}
		first, n := utf8.DecodeRuneInString(name)
		return tag, string(unicode.ToUpper(first)) + name[n:]
	}
	count := map[string]int{}
	for _, c := range l.Codes {
		_, name := base(c)
		count[name]++
	}
	out := make([]wikiLanguage, 0, len(l.Codes))
	for _, c := range l.Codes {
		tag, name := base(c)
		if region, conf := tag.Region(); count[name] > 1 && conf == language.Exact {
			if namer := display.Regions(tag); namer != nil && namer.Name(region) != "" {
				name += " (" + namer.Name(region) + ")"
			} else {
				name += " (" + region.String() + ")"
			}
		}
		out = append(out, wikiLanguage{Code: c, Name: name, Folder: path.Join(l.Dir, c)})
	}
	return out
}

// pickLanguage is the wiki's code for want, a language tag or several with commas
// between them, the best first (as a browser lists them). Case does not count, and "-"
// is as good as "_". A language the wiki does not have in that region is found in
// another ("de-AT" is "de"). When the wiki has none, it is the default language's.
func pickLanguage(l validate.Languages, want string) string {
	norm := func(c string) string { return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(c), "-", "_")) }
	base := func(c string) string { b, _, _ := strings.Cut(norm(c), "_"); return b }
	for _, w := range strings.Split(want, ",") {
		for _, same := range []func(string) string{norm, base} {
			for _, c := range l.Codes {
				if same(c) == same(w) {
					return c
				}
			}
		}
	}
	if len(l.Codes) == 0 {
		return ""
	}
	return l.Codes[0]
}

// menuOf says which menu of a page set is wanted.
type menuOf struct {
	lang   string // of its languages; the default when empty or unknown
	files  bool   // every folder as it is, all languages
	hidden bool   // hidden pages too: the editor view
}

// menu is wiki.tree's answer for pages.
//
// Where there are guide files the menu is theirs (guideMenu), else the folders'.
//
// In a wiki with languages it is one language's: what is in its folder, without the
// folder itself, and beside it the pages outside the language folders that are not
// another language's. Slugs and paths stay whole ("de/tides"). A page nobody has
// translated is not in it. The root page is the language's, else the default
// language's, else the wiki's own.
//
// **Ensures:** with files, or in a wiki with one language, the nodes are the folders
// as they are.
func (s *server) menu(pages map[string]*wikitree.Page, guides map[string]guideFile, want menuOf) treeResponse {
	l := languagesOf(s.scope)
	out := treeResponse{Lang: pickLanguage(l, want.lang), Languages: wikiLanguages(l)}
	if want.files {
		out.Nodes, out.Root = wikitree.BuildTreeFor(pages, want.hidden), wikitree.RootPage(pages, want.hidden)
		return out
	}
	dirs := []string{""}
	if len(l.Codes) > 0 {
		dirs = []string{path.Join(l.Dir, out.Lang), path.Join(l.Dir, l.Codes[0]), ""}
	}
	for _, dir := range dirs {
		if out.Root = wikitree.FolderPage(pages, dir, want.hidden); out.Root != nil {
			break
		}
	}
	if len(guides) > 0 {
		out.Nodes = guideMenu(l, out.Lang, pages, guides, want.hidden)
	} else {
		out.Nodes = folderMenu(l, out.Lang, pages, want.hidden)
	}
	return out
}

// folderMenu is the menu that the folders make.
func folderMenu(l validate.Languages, lang string, pages map[string]*wikitree.Page, hidden bool) []*wikitree.PageNode {
	if len(l.Codes) == 0 {
		return wikitree.BuildTreeFor(pages, hidden)
	}
	has := hasPage(pages)
	outside := map[string]*wikitree.Page{}
	for slug, p := range pages {
		if folder, _ := l.Folder(p.Path); folder != "" {
			continue
		}
		if code := l.Of(has, p.Path); code == "" || strings.EqualFold(code, lang) {
			outside[slug] = p
		}
	}
	return wikitree.Merge(wikitree.BuildFolder(pages, path.Join(l.Dir, lang), hidden), wikitree.BuildTreeFor(outside, hidden))
}

// hasPage reports whether pages holds the page of a path.
func hasPage(pages map[string]*wikitree.Page) func(string) bool {
	return func(p string) bool {
		slug, ok := strings.CutSuffix(p, ".md")
		return ok && pages[slug] != nil
	}
}

// pageLanguage is a page in one language. Older is set on a translation that has not
// changed since the default language's page did.
type pageLanguage struct {
	Code  string `json:"code"`
	Path  string `json:"path"`
	Older bool   `json:"older,omitempty"`
}

// languages is wiki.languages: the languages the page at path is in, the default
// language first, and lang, the one of path itself. Both are empty for a page of no
// one language, and in a wiki that has only one. A store that keeps no history, or
// one that fails to answer, leaves older out.
func (s *server) languages(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug  string `json:"slug"`
		Path  string `json:"path"`
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	file, err := resolvePagePath(req.Slug, req.Path)
	if err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	versions, store, err := s.listedPages(ctx, draft)
	if err != nil {
		return nil, err
	}
	if _, ok := versions[file]; !ok {
		return nil, pageNotFound("wiki: page not found: %s", file)
	}
	has := func(p string) bool { _, ok := versions[p]; return ok }
	l := languagesOf(s.scope)
	out := struct {
		Path      string         `json:"path"`
		Lang      string         `json:"lang"`
		Languages []pageLanguage `json:"languages"`
	}{file, l.Of(has, file), []pageLanguage{}}
	if out.Lang != "" {
		out.Lang = pickLanguage(l, out.Lang)
		for _, code := range l.Codes {
			if at := l.In(has, code, file); at != "" {
				out.Languages = append(out.Languages, pageLanguage{Code: code, Path: at})
			}
		}
	}
	s.markOlder(ctx, store, draft, versions, l, out.Languages)
	return json.Marshal(out)
}

// listedPages are the files of a draft, or of the published pages, with their
// versions, and the store they are in.
func (s *server) listedPages(ctx context.Context, draft string) (map[string]string, backend.Store, error) {
	out := map[string]string{}
	if draft == "" {
		if !s.isLoaded() {
			return nil, nil, s.waitingErr()
		}
		s.mu.RLock()
		defer s.mu.RUnlock()
		for _, p := range s.pages {
			out[p.Path] = p.Version
		}
		return out, s.src, nil
	}
	store, err := s.draftSource(draft)
	if err != nil {
		return nil, nil, err
	}
	files, err := store.List(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("wiki: list draft %s: %w", draft, err)
	}
	for _, f := range files {
		out[f.Path] = f.Version
	}
	return out, store, nil
}

// markOlder sets Older on the translations among list that changed before the default
// language's page did.
func (s *server) markOlder(ctx context.Context, store backend.Store, draft string, versions map[string]string, l validate.Languages, list []pageLanguage) {
	if len(list) < 2 || !strings.EqualFold(list[0].Code, l.Codes[0]) {
		return
	}
	v, ok := backend.As[backend.Versions](store, backend.CapVersions)
	if !ok {
		return
	}
	source, err := s.changed.of(ctx, v, draft, list[0].Path, versions[list[0].Path])
	for i := 1; i < len(list) && err == nil; i++ {
		var at time.Time
		if at, err = s.changed.of(ctx, v, draft, list[i].Path, versions[list[i].Path]); err == nil {
			list[i].Older = !at.IsZero() && at.Before(source)
		}
	}
	if err != nil {
		log.Printf("wiki: the age of the translations of %s: %v", list[0].Path, err)
	}
}

// changedTimes remembers when a version of a file came to its path. A question to git
// costs a walk through the history, and the answer for one version of one path is the
// same in every draft and after every other change.
type changedTimes struct {
	mu sync.Mutex
	at map[string]time.Time
}

// maxChangedTimes bounds the memory: beyond it everything is asked again.
const maxChangedTimes = 20_000

func (c *changedTimes) of(ctx context.Context, v backend.Versions, draft, file, version string) (time.Time, error) {
	key := version + " " + file
	c.mu.Lock()
	at, ok := c.at[key]
	c.mu.Unlock()
	if ok && version != "" {
		return at, nil
	}
	at, err := v.Changed(ctx, draft, file)
	if err != nil {
		return at, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.at == nil || len(c.at) >= maxChangedTimes {
		c.at = map[string]time.Time{}
	}
	c.at[key] = at
	return at, nil
}
