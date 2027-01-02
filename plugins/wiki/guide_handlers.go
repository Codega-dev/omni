package main

// wiki.guides and wiki.guide: the guide files of a wiki for the people who edit them, and
// the check of them that every save and publish runs. guides.go reads them for the menu.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/manifest"
	"example.com/omni-plugin-wiki/internal/urlize"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

func isGuide(file string) bool { return strings.HasSuffix(file, manifest.Ext) }

// guideKind has guide files checked with the pages: a line that leads nowhere is an
// error like a broken link, so a page that a guide lists is not deleted unnoticed.
var guideKind = validate.FileKind{
	Ext:   manifest.Ext,
	Parse: func(src []byte) any { return src },
	Check: func(v *validate.View, files map[string]any) map[string][]validate.Finding {
		w := manifest.NewWiki(v.Languages(), v.Files())
		out := map[string][]validate.Finding{}
		for file, text := range files {
			_, problems := w.Read(file, text.([]byte))
			for _, p := range problems {
				out[file] = append(out[file], validate.Finding{
					Severity: validate.SeverityError, Message: p.Message, Code: "guide_" + p.Kind, Line: p.Line,
					Anchor: validate.Anchor{Kind: validate.AnchorFile, Target: p.Path},
				})
			}
		}
		return out
	},
}

// guideContent is the text a guide file is written with. Its paths and names have no
// front matter around them, and a guide with nothing in it yet is a guide.
func (s *server) guideContent(ctx context.Context, draft string, f fileSave) ([]byte, error) {
	if f.source == nil {
		return nil, fmt.Errorf("wiki: save %s: a guide is sent as source", f.path)
	}
	if f.review != nil {
		return nil, fmt.Errorf("wiki: save %s: a guide has no review", f.path)
	}
	if f.base == nil {
		store := s.src
		if draft != "" {
			var err error
			if store, err = s.draftSource(draft); err != nil {
				return nil, err
			}
		}
		if _, err := store.Read(ctx, f.path); err != nil {
			return nil, pageNotFound("wiki: no guide at %s (send base_version \"\" to create it)", f.path)
		}
	}
	return []byte(*f.source), nil
}

// guideSet is the guides of the published pages or of a draft, with all they can name.
type guideSet struct {
	s     *server
	langs validate.Languages
	// lang is the language that titles are in where a guide has no language of its own.
	lang   string
	snap   *validate.Snapshot
	wiki   *manifest.Wiki
	pages  map[string]*wikitree.Page
	guides map[string]guideFile
	all    []string // the pages' paths, sorted
}

func (s *server) guideSetOf(ctx context.Context, draft, lang string) (*guideSet, error) {
	if s.val == nil {
		return nil, errNeeds(backend.CapVersions)
	}
	g := &guideSet{s: s, langs: languagesOf(s.scope)}
	g.lang = pickLanguage(g.langs, lang)
	var err error
	if draft == "" {
		if !s.isLoaded() {
			return nil, s.waitingErr()
		}
		s.mu.RLock()
		g.pages, g.guides = s.pages, s.guides
		s.mu.RUnlock()
	} else if g.pages, g.guides, err = s.buildWorktreePages(ctx, draft); err != nil {
		return nil, fmt.Errorf("wiki: read draft %s: %w", draft, err)
	}
	if g.snap, err = s.val.Snapshot(ctx, draft); err != nil {
		return nil, fmt.Errorf("wiki: read the files: %w", err)
	}
	files := make([]string, 0, len(g.snap.Files()))
	for f := range g.snap.Files() {
		files = append(files, f)
	}
	g.wiki = manifest.NewWiki(g.langs, files)
	for _, p := range g.pages {
		g.all = append(g.all, p.Path)
	}
	slices.Sort(g.all)
	return g, nil
}

func (g *guideSet) read(file string) ([]byte, bool) { f, ok := g.guides[file]; return f.text, ok }

func (g *guideSet) page(file string) *wikitree.Page {
	return g.pages[strings.TrimSuffix(file, ".md")]
}

// own is the guide's page, its title, and where its page is or would be made: in the
// language folder, or beside the guide in a wiki with one language.
func (g *guideSet) own(file string) (title, page string, exists bool) {
	in := guideAt(g.langs, file, g.lang, g.all, g.read)
	if own := in.frontPage(file, g.all); own != "" {
		return g.page(own).DisplayTitle(), own, true
	}
	page = strings.TrimSuffix(file, manifest.Ext) + ".md"
	if in.root != "" {
		page = path.Join(in.root, path.Base(page))
	}
	return guideTitle(g.langs, file, g.all, g.page, g.read), page, false
}

// guideList serves wiki.guides { draft?, lang? }: the guide files, by title.
//
// problems counts the lines somebody should look at: each problem of wiki.validate, and
// each page that a language does not have. folder is where a new guide goes, the folder
// that has the most of them. With rows it answers for the plugin's page: see guideRows.
func (s *server) guideList(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft string `json:"draft"`
		Lang  string `json:"lang"`
		Rows  bool   `json:"rows"`
		plugin.Window
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	g, err := s.guideSetOf(ctx, strings.TrimSpace(req.Draft), req.Lang)
	if err != nil {
		return nil, err
	}
	folder, rows := g.list()
	if req.Rows {
		return json.Marshal(guideRows(rows, strings.TrimSpace(req.Draft), s.offered(ctx).Edit, req.Window))
	}
	return json.Marshal(struct {
		Folder string     `json:"folder"`
		Guides []guideRow `json:"guides"`
	}{folder, rows})
}

// guideRow is a guide of a list, with its own page if there is one.
type guideRow struct {
	Path     string `json:"path"`
	Title    string `json:"title"`
	Page     string `json:"page,omitempty"`
	Problems int    `json:"problems"`
}

// list are the guides by title, and the folder a new one goes to.
func (g *guideSet) list() (string, []guideRow) {
	rows := []guideRow{}
	count := map[string]int{}
	for file, f := range g.guides {
		r := guideRow{Path: file}
		var own string
		var exists bool
		if r.Title, own, exists = g.own(file); exists {
			r.Page = own
		}
		lines, problems := g.wiki.Read(file, f.text)
		r.Problems = len(problems)
		for _, l := range lines {
			if len(l.Missing) > 0 {
				r.Problems++
			}
		}
		rows = append(rows, r)
		count[path.Dir(file)]++
	}
	slices.SortFunc(rows, func(a, b guideRow) int {
		if c := strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)); c != 0 {
			return c
		}
		return strings.Compare(a.Path, b.Path)
	})
	folder, most := strings.Trim(g.s.scope.ContentDir, "./"), 0
	for dir, n := range count {
		if dir == "." {
			dir = ""
		}
		if n > most || n == most && (len(dir) < len(folder) || len(dir) == len(folder) && dir < folder) {
			folder, most = dir, n
		}
	}
	return folder, rows
}

// guideCreate is wiki.guide.create: a guide with nothing in it, and its own page with the
// title and the caller as owner. The page's name comes from the title, and the guide has
// the page's name.
//
// Request: { draft, title }. Answer: { draft, path } of the guide.
//
// **On error:** no draft, no title, or a guide that has the name.
func (s *server) guideCreate(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft string `json:"draft"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft, title := strings.TrimSpace(req.Draft), strings.Join(strings.Fields(req.Title), " ")
	switch {
	case draft == "":
		return nil, errors.New("wiki: a guide is made in a draft")
	case title == "":
		return nil, errors.New("wiki: a guide needs a title")
	}
	g, err := s.guideSetOf(ctx, draft, "")
	if err != nil {
		return nil, err
	}
	folder, _ := g.list()
	home := folder
	if len(g.langs.Codes) > 0 {
		home = path.Join(g.langs.Dir, g.langs.Codes[0])
	}
	existing, err := s.existing(ctx, draft)
	if err != nil {
		return nil, err
	}
	page, _ := urlize.Unique(home, title, false, existing)
	file := path.Join(folder, strings.TrimSuffix(path.Base(page), ".md")+manifest.Ext)
	if _, taken := g.guides[file]; taken {
		return nil, fmt.Errorf("wiki: there is a guide %s already: choose another title", path.Base(file))
	}
	id, _ := plugin.IdentityFromContext(ctx)
	front := "---\ntitle: " + yamlLine(title) + "\n"
	if name, _ := nameIn(s.peopleNamed(ctx, []string{id.UserID}), id.UserID); name != "" {
		front += "owner: " + yamlLine(name) + "\n"
	}
	none, text := "", ""
	front += "---\n\n"
	saved, err := s.saveFiles(ctx, saveJob{draft: draft, message: "Create the guide " + title,
		files: []fileSave{{path: file, source: &text, base: &none}, {path: page, source: &front, base: &none}}})
	if err != nil {
		return nil, err
	}
	if saved.Status != statusSaved {
		return nil, fmt.Errorf("wiki: the guide was not created: %s", saveRefusal(saved))
	}
	return json.Marshal(struct {
		Draft string `json:"draft"`
		Path  string `json:"path"`
	}{draft, file})
}

// yamlLine is a value of a page's settings that is one line of text, quoted where plain
// text would be read as something else.
func yamlLine(s string) string {
	if plainYAML.MatchString(s) && !slices.Contains([]string{"true", "false", "null", "yes", "no", "on", "off", "y", "n"}, strings.ToLower(s)) {
		return s
	}
	return strconv.Quote(s)
}

var plainYAML = regexp.MustCompile(`^\p{L}([\p{L}\p{N} _,.()/&'-]*[\p{L}\p{N}_,.()/&'-])?$`)

// guideLine is a line of a guide that names a file.
type guideLine struct {
	Line  int    `json:"line"`
	Path  string `json:"path"` // as written, without '$'
	Kind  string `json:"kind"` // page or guide
	Intro bool   `json:"intro,omitempty"`
	Title string `json:"title"`
	// File is what the line leads to, in the language asked for when that has it. Empty
	// for a line that leads nowhere.
	File string `json:"file,omitempty"`
	// Missing are the languages that do not have the page.
	Missing []string `json:"missing,omitempty"`
}

type guideProblem struct {
	Line    int    `json:"line"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type guideReply struct {
	Path  string `json:"path"`
	Title string `json:"title"`
	// Page is the guide's own page, or where it would be.
	Page       string `json:"page"`
	PageExists bool   `json:"page_exists"`
	// Source, Version and Head are of the file, absent when the request brought a text.
	Source   *string        `json:"source,omitempty"`
	Version  string         `json:"version,omitempty"`
	Head     string         `json:"head,omitempty"`
	Lines    []guideLine    `json:"lines"`
	Problems []guideProblem `json:"problems"`
}

// guide serves wiki.guide { path, draft?, lang?, source? }: a guide file with what each of
// its lines leads to. With source it is that text, not saved yet, as the guide at path.
//
// **On a path without a file, and no source:** NOT_FOUND.
func (s *server) guide(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Path   string  `json:"path"`
		Draft  string  `json:"draft"`
		Lang   string  `json:"lang"`
		Source *string `json:"source"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	file := strings.TrimSpace(req.Path)
	if !isGuide(file) {
		return nil, errors.New("wiki: a guide file ends in " + manifest.Ext)
	}
	if err := checkRelPath(file); err != nil {
		return nil, err
	}
	g, err := s.guideSetOf(ctx, strings.TrimSpace(req.Draft), req.Lang)
	if err != nil {
		return nil, err
	}
	out := guideReply{Path: file, Lines: []guideLine{}, Problems: []guideProblem{}}
	text := ""
	if req.Source != nil {
		text = *req.Source
	} else {
		have, ok := g.guides[file]
		if !ok {
			return nil, pageNotFound("wiki: no guide at %s", file)
		}
		text = string(have.text)
		out.Source, out.Version, out.Head = &text, have.version, g.snap.Head
	}
	out.Title, out.Page, out.PageExists = g.own(file)
	lines, problems := g.wiki.Read(file, []byte(text))
	for _, p := range problems {
		out.Problems = append(out.Problems, guideProblem{p.Line, "guide_" + p.Kind, p.Message})
	}
	for _, l := range lines {
		row := guideLine{Line: l.Line, Path: l.Path, Kind: "page", Intro: l.Intro, Missing: l.Missing, File: l.Files[g.lang]}
		if l.Guide {
			row.Kind = "guide"
		}
		for _, code := range append([]string{""}, g.langs.Codes...) {
			if row.File == "" {
				row.File = l.Files[code]
			}
		}
		if p := g.page(row.File); p != nil && !l.Guide {
			row.Title = p.DisplayTitle()
		} else if l.Guide && row.File != "" {
			row.Title, _, _ = g.own(row.File)
		} else {
			row.Title = wikitree.Titleize(strings.TrimSuffix(path.Base(l.Path), path.Ext(l.Path)))
		}
		out.Lines = append(out.Lines, row)
	}
	return json.Marshal(out)
}
