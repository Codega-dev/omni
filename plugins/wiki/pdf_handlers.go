package main

// wiki.pdf and wiki.pdf.outline: a page, a folder or a guide as a PDF.
//
// A guide's PDF is larger than a plugin reply may be, so the document is
// always stored in the caller's group's file storage and answered by id, with a
// short link to its bytes: who may read a page may have its PDF, and needs no
// grant on Files for it (as with images, image_handlers.go).

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"log"
	"path"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"go.yaml.in/yaml/v3"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/frontmatter"
	"example.com/omni-plugin-wiki/internal/images"
	"example.com/omni-plugin-wiki/internal/manifest"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// The errors the PDF handlers answer. None of them names anything on the
// server; what went wrong is logged.
var (
	// errPDFNotFound is also what a caller outside the group is told, so the
	// answer does not say which pages exist.
	errPDFNotFound = pageNotFound("wiki: page not found")
	errPDFFailed   = errors.New("wiki: could not make the PDF")
	errPDFExclude  = errors.New("wiki: exclude needs partial: true on the page, or on the page of the guide or folder")
	errPDFEmpty    = errors.New("wiki: there is nothing to print")
	errPDFNoGroup  = errors.New("wiki: you are in no group, so there is nowhere to keep the PDF")
)

// pdfFailed logs why and answers errPDFFailed.
func pdfFailed(what string, err error) error {
	log.Printf("wiki: pdf: %s: %v", what, err)
	return errPDFFailed
}

// pdfTarget names what to print: exactly one of Path, Folder and Guide.
type pdfTarget struct {
	Path   string `json:"path"`
	Folder string `json:"folder"`
	Guide  string `json:"guide"`
	Draft  string `json:"draft"`
	Lang   string `json:"lang"`
}

type pdfReply struct {
	FileID string `json:"file_id"`
	// URL reads the PDF without credentials until ExpiresAt (RFC 3339).
	URL       string `json:"url"`
	ExpiresAt string `json:"expires_at"`

	Name    string   `json:"name"`
	Pages   int      `json:"pages"`
	Bytes   int      `json:"bytes"`
	Partial bool     `json:"partial"`
	LeftOut []string `json:"left_out"`
}

type pdfOutlineEntry struct {
	Level int    `json:"level"`
	Title string `json:"title"`
	// Path is what wiki.pdf's exclude takes: a page's place, or '#' and a
	// section's name. Of one page, '#' and the id of a heading.
	Path string `json:"path"`
}

// pdfStranded is a link from a page that would print to one that exclude leaves out.
type pdfStranded struct {
	Path      string `json:"path"`
	Title     string `json:"title"`
	Text      string `json:"text"`
	LeftOut   string `json:"left_out"`
	LeftTitle string `json:"left_title"`
}

type pdfOutlineReply struct {
	Title          string            `json:"title"`
	PartialAllowed bool              `json:"partial_allowed"`
	Entries        []pdfOutlineEntry `json:"entries"`
	// Stranded are the links that would print as plain text without what exclude names.
	Stranded []pdfStranded `json:"stranded"`
}

// pdfLinkTTL is how long the link to a PDF works.
const pdfLinkTTL = 5 * time.Minute

// pdfAnswer is r with the link to its file. The link lets whoever has it read the
// file, so it is never logged.
func (s *server) pdfAnswer(ctx context.Context, r pdfReply) ([]byte, error) {
	if s.files == nil {
		return nil, pdfFailed("link", errors.New("no file storage"))
	}
	expires := time.Now().Add(pdfLinkTTL)
	link, err := s.files.link(ctx, r.FileID, pdfLinkTTL)
	if err != nil {
		return nil, pdfFailed("link to "+r.FileID, err)
	}
	r.URL, r.ExpiresAt = link, expires.UTC().Format(time.RFC3339)
	return json.Marshal(r)
}

// pdfSize is what a reply says about a stored PDF.
type pdfSize struct{ pages, bytes int }

// pdf serves wiki.pdf.
//
// **Requires:** one of path, folder and guide. group_id, when given, is a group
// the caller is in; without it theirs is chosen as for images (callerReadGroup).
// **Ensures:** the document is in that group's storage, and the answer has a link
// to it that works for pdfLinkTTL. A whole document
// already stored there is answered without drawing; a partial one is drawn on
// every request, under a name no later request looks up. A published page whose
// text has a PDF in the archive is answered with that file, and with archived,
// the file it names (pdfArchived).
// **On a caller outside the group, or a target that does not exist:**
// errPDFNotFound, and nothing is drawn or stored.
// **On a caller in no group:** errPDFNoGroup: there is nowhere to keep it. It has no
// code, since the caller may read the page and a client can print it itself.
func (s *server) pdf(ctx context.Context, body []byte) ([]byte, error) {
	now := time.Now()
	var req struct {
		pdfTarget
		GroupID string   `json:"group_id"`
		Exclude []string `json:"exclude"`
		// Archived names a PDF of the page's archive (pdf_archive.go).
		Archived string `json:"archived"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	group := strings.TrimSpace(req.GroupID)
	if group == "" {
		var err error
		if group, err = callerReadGroup(ctx); err != nil {
			return nil, errPDFNoGroup
		}
	} else if !pdfCallerIn(ctx, group) {
		return nil, errPDFNotFound
	}
	if name := strings.TrimSpace(req.Archived); name != "" {
		return s.pdfArchived(ctx, group, req.pdfTarget, req.Exclude, name)
	}
	if s.pdfs == nil {
		return nil, pdfFailed("store", errors.New("no file storage"))
	}

	snap, sel, err := s.pdfSelect(ctx, req.pdfTarget)
	if err != nil {
		return nil, err
	}
	var excludes []string
	for _, x := range req.Exclude {
		if x = strings.TrimSpace(x); x != "" {
			excludes = append(excludes, x)
		}
	}
	partial := len(excludes) > 0
	if partial && !sel.partialAllowed {
		return nil, errPDFExclude
	}
	// A published page whose text has a PDF in the archive is that file.
	if page := strings.TrimSpace(req.Path); page != "" && snap.draft == "" && !partial {
		if file, ok := s.archiveOfPage(snap.versions, page); ok {
			return s.archiveReply(ctx, group, snap, file)
		}
	}

	pages, leftOut := sel.single, []string(nil)
	if pages == nil {
		var stranded []pdf.Link
		pages, stranded = pdf.Select(sel.entries, excludes)
		for _, l := range stranded {
			leftOut = append(leftOut, l.To)
		}
		slices.Sort(leftOut)
		leftOut = slices.Compact(leftOut)
	} else if partial {
		pages[0].Markdown = pdf.Cut(pages[0].Markdown, excludes)
	}
	if len(pages) == 0 {
		return nil, errPDFEmpty
	}
	doc, err := s.pdfDocument(ctx, snap, sel, pages)
	if err != nil {
		return nil, err
	}
	if partial {
		doc.Stamp = pdf.CoverWordsFor(doc.Language).Generated + " " + now.UTC().Format("2006-01-02 15:04 MST")
	}

	// Without commits the finished document's own hash stands for the
	// commit, so it has to be assembled before the lookup.
	commit := snap.commit
	if commit == "" {
		if err := s.pdfFill(ctx, snap, sel, &doc, now); err != nil {
			return nil, err
		}
		raw, err := json.Marshal(doc)
		if err != nil {
			return nil, pdfFailed("hash", err)
		}
		commit = fmt.Sprintf("content:%x", sha256.Sum256(raw))
	}

	reply := pdfReply{Name: pdfName(doc.Title), Partial: partial, LeftOut: leftOut}
	if reply.LeftOut == nil {
		reply.LeftOut = []string{}
	}

	var filename string
	if partial {
		// A partial document still has to be delivered by file id. Its name
		// is random, so it is never found again or reused.
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, pdfFailed("name", err)
		}
		filename = "partial-" + hex.EncodeToString(nonce[:]) + ".pdf"
	} else {
		paths := []string{sel.source}
		for _, pg := range doc.Pages {
			paths = append(paths, pg.Place)
		}
		version, sum := glimmerModule()
		filename = pdfStorageName(commit, snap.draft, paths, excludes, sel.lang, s.brand.Hash(), version, sum)
		id, found, err := s.pdfs.findPDF(ctx, group, filename)
		if err != nil {
			return nil, pdfFailed("lookup", err)
		}
		if found {
			size, err := s.storedPDFSize(ctx, group, id)
			if err != nil {
				return nil, pdfFailed("stored file "+id, err)
			}
			reply.FileID, reply.Pages, reply.Bytes = id, size.pages, size.bytes
			return s.pdfAnswer(ctx, reply)
		}
	}

	if snap.commit != "" {
		if err := s.pdfFill(ctx, snap, sel, &doc, now); err != nil {
			return nil, err
		}
	}
	draw := s.drawPDF
	if draw == nil {
		draw = pdf.Render
	}
	data, err := draw(ctx, doc)
	if err != nil {
		return nil, pdfFailed("draw", err)
	}
	id, err := s.pdfs.storePDF(ctx, group, filename, data)
	if err != nil {
		return nil, pdfFailed("store", err)
	}
	size := pdfSize{pages: countPDFPages(data), bytes: len(data)}
	s.pdfSizes.Store(group+"\x00"+id, size)
	reply.FileID, reply.Pages, reply.Bytes = id, size.pages, size.bytes
	return s.pdfAnswer(ctx, reply)
}

// pdfOutline serves wiki.pdf.outline: what a folder or a guide prints, in order, or the
// sections of a page. A section of a guide that has a page of its own is followed by that
// page, so that either can be left out. With exclude it also tells which links that
// would strand, for a person to decide before printing. With rows it answers for the
// plugin's page, which chooses what to print: see printRows.
func (s *server) pdfOutline(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		pdfTarget
		Exclude []string `json:"exclude"`
		printAsk
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	_, sel, err := s.pdfSelect(ctx, req.pdfTarget)
	if err != nil {
		return nil, err
	}
	reply := pdfOutlineReply{Title: sel.title, PartialAllowed: sel.partialAllowed, Entries: []pdfOutlineEntry{}, Stranded: []pdfStranded{}}
	if sel.single != nil {
		for _, h := range pdf.Sections(sel.title, sel.single[0].Markdown) {
			reply.Entries = append(reply.Entries, pdfOutlineEntry{Level: h.Level, Title: h.Title, Path: "#" + h.ID})
		}
		if req.Rows {
			return json.Marshal(printRows(reply, true, req.Exclude, req.printAsk, nil))
		}
		return json.Marshal(reply)
	}
	titles := map[string]string{}
	add := func(level int, title, place string) {
		titles[place] = title
		reply.Entries = append(reply.Entries, pdfOutlineEntry{Level: level, Title: title, Path: place})
	}
	for _, e := range pdf.Printed(sel.entries) {
		switch {
		case e.Section == "":
			add(e.Level, e.Title, e.Place)
		case e.Intro == "":
			add(e.Level, cmp.Or(e.Title, e.Section), "#"+e.Section)
		default:
			add(e.Level, e.Title, "#"+e.Section)
			add(e.Level+1, e.Title, e.Intro)
		}
	}
	strandedBy := func(exclude []string) (out []pdfStranded) {
		if len(exclude) == 0 {
			return nil
		}
		_, stranded := pdf.Select(sel.entries, exclude)
		for _, l := range stranded {
			out = append(out, pdfStranded{l.From, titles[l.From], l.Text, l.To, titles[l.To]})
		}
		return out
	}
	if req.Rows {
		return json.Marshal(printRows(reply, false, req.Exclude, req.printAsk, strandedBy))
	}
	reply.Stranded = append(reply.Stranded, strandedBy(req.Exclude)...)
	return json.Marshal(reply)
}

// pdfCallerIn reports whether the caller may put files in group, by the rule
// git applies: a plugin or the server has checked its own user, anyone else
// must be a member.
func pdfCallerIn(ctx context.Context, group string) bool {
	if g := repoGroup(ctx); g != "" {
		return g == group
	}
	id, ok := plugin.IdentityFromContext(ctx)
	if !ok {
		return false
	}
	return id.Kind == "plugin" || id.Kind == plugin.KindServer || slices.Contains(id.GroupIDs, group)
}

// pdfSnapshot is the repository as one document reads it. With a store that has
// blobs and versions every read is the blob listed at one commit, pages and pictures alike.
type pdfSnapshot struct {
	store backend.Store
	draft string
	// commit is the listed head, "" for a source without commits.
	commit string
	// versions is every listed file's version by path.
	versions map[string]string
	// pinned reads by listed version; nil reads by path.
	pinned func(ctx context.Context, version string) ([]byte, error)
	// loaded is the served pages by path, reused when their version matches.
	loaded map[string]*wikitree.Page
	raw    map[string][]byte
}

// pdfSnapshotOf lists the default branch, or draft's copy of it.
func (s *server) pdfSnapshotOf(ctx context.Context, draft string) (*pdfSnapshot, error) {
	snap := &pdfSnapshot{store: s.src, draft: draft, versions: map[string]string{}, raw: map[string][]byte{}}
	// A draft that cannot be listed holds no page the caller can name.
	missing := func(err error) error {
		if draft == "" {
			return pdfFailed("list", err)
		}
		log.Printf("wiki: pdf: list draft %q: %v", draft, err)
		return errPDFNotFound
	}
	if draft != "" {
		if s.gitAt == nil {
			return nil, errNeeds(backend.CapDrafts)
		}
		store, err := s.draftSource(draft)
		if err != nil {
			return nil, missing(err)
		}
		snap.store = store
	} else {
		snap.loaded = map[string]*wikitree.Page{}
		s.mu.RLock()
		for _, p := range s.pages {
			snap.loaded[p.Path] = p
		}
		s.mu.RUnlock()
	}

	var files []backend.FileMeta
	blobs, hasBlobs := backend.As[backend.Blobs](snap.store, backend.CapBlobs)
	versions, hasVersions := backend.As[backend.Versions](snap.store, backend.CapVersions)
	if hasBlobs && hasVersions {
		listing, err := blobs.Listing(ctx)
		if err != nil {
			return nil, missing(err)
		}
		snap.pinned, snap.commit = versions.ReadVersion, listing.Head
		files = slices.Concat(listing.Pages, listing.Assets)
	} else {
		var err error
		if files, err = snap.store.List(ctx); err != nil {
			return nil, missing(err)
		}
	}
	for _, f := range files {
		snap.versions[f.Path] = f.Version
	}
	return snap, nil
}

func (sn *pdfSnapshot) read(ctx context.Context, file string) ([]byte, error) {
	if raw, ok := sn.raw[file]; ok {
		return raw, nil
	}
	var raw []byte
	var err error
	if sn.pinned != nil {
		version, ok := sn.versions[file]
		if !ok {
			return nil, fmt.Errorf("%s is not in the listing", file)
		}
		raw, err = sn.pinned(ctx, version)
	} else {
		raw, err = sn.store.Read(ctx, file)
	}
	if err != nil {
		return nil, err
	}
	sn.raw[file] = raw
	return raw, nil
}

// page parses the page at file, which must be listed.
func (sn *pdfSnapshot) page(ctx context.Context, file string) (*wikitree.Page, error) {
	if p := sn.loaded[file]; p != nil && p.Version != "" && p.Version == sn.versions[file] {
		return p, nil
	}
	raw, err := sn.read(ctx, file)
	if err != nil {
		return nil, err
	}
	return wikitree.ParsePage(file, raw)
}

// pdfSelection is a resolved target.
type pdfSelection struct {
	// source says what was asked for, for the stored file's name.
	source string
	// head is the document's own page: the page, the guide or the folder's
	// page. A folder may have none, and a guide file has its front page or none.
	head string
	// root is the folder the places in entries are relative to.
	root  string
	title string
	lang  string
	// single is the one page of a page target; entries is the content of a
	// folder or a guide.
	single         []pdf.Page
	entries        []pdf.Entry
	partialAllowed bool

	// deck is the text of a page target that is a deck of slides, whose page in
	// single then has none.
	deck string
}

// pdfSelect resolves a target against the default branch or a draft.
func (s *server) pdfSelect(ctx context.Context, t pdfTarget) (*pdfSnapshot, *pdfSelection, error) {
	page, folder, guide := strings.TrimSpace(t.Path), strings.TrimSpace(t.Folder), strings.TrimSpace(t.Guide)
	given := 0
	for _, v := range []string{page, folder, guide} {
		if v != "" {
			given++
		}
	}
	if given != 1 {
		return nil, nil, errors.New("wiki: give one of path, folder or guide")
	}
	snap, err := s.pdfSnapshotOf(ctx, strings.TrimSpace(t.Draft))
	if err != nil {
		return nil, nil, err
	}

	sel := &pdfSelection{}
	switch {
	case folder != "":
		err = s.pdfFolder(ctx, snap, sel, folder)
	case strings.HasSuffix(guide, manifest.Ext):
		err = s.pdfGuideFile(ctx, snap, sel, guide, t.Lang)
	default:
		file := page + guide // only one of them is set
		if _, err := resolvePagePath("", file); err != nil {
			return nil, nil, errPDFNotFound
		}
		if _, ok := snap.versions[file]; !ok {
			return nil, nil, errPDFNotFound
		}
		p, perr := snap.page(ctx, file)
		if perr != nil {
			return nil, nil, pdfFailed("read "+file, perr)
		}
		sel.head, sel.title = file, pdfTitle(p)
		if err := snap.partial(ctx, sel); err != nil {
			return nil, nil, err
		}
		if page != "" {
			sel.source = "page:" + file
			sel.single = []pdf.Page{{Level: 1, Title: sel.title, Place: file, Markdown: string(p.Body)}}
			if p.Deck != nil {
				sel.deck, sel.single[0].Markdown = string(p.Deck), ""
			}
		} else {
			sel.source = "guide:" + file
			err = s.pdfGuide(ctx, snap, sel, p, strings.TrimSpace(t.Lang))
		}
	}
	if err != nil {
		return nil, nil, err
	}

	// The slash lets a folder that is itself a language folder count.
	_, at, _ := strings.Cut(sel.source, ":")
	_, pathLang := s.languageFolder(at + "/")
	for _, lang := range []string{sel.lang, strings.TrimSpace(t.Lang), pathLang, s.scope.DefaultLanguage, "en"} {
		if lang != "" {
			sel.lang = lang
			break
		}
	}
	return snap, sel, nil
}

// pdfFolder lays out a folder of the sidebar tree.
func (s *server) pdfFolder(ctx context.Context, snap *pdfSnapshot, sel *pdfSelection, folder string) error {
	pages := map[string]*wikitree.Page{}
	for file := range snap.versions {
		if !wikitree.IsPage(file) {
			continue
		}
		p, err := snap.page(ctx, file)
		if err != nil {
			log.Printf("wiki: pdf: read %s: %v", file, err)
			continue
		}
		pages[p.Slug] = p
	}
	sel.entries = manifest.Folder(wikitree.BuildTree(pages), folder, pages)
	if len(sel.entries) == 0 {
		return errPDFNotFound
	}
	withoutDecks(sel.entries)
	dir := strings.TrimSuffix(folder, "/")
	if base := path.Base(dir); base == "index" || base == "_index" || base == "_index.ss" {
		dir = path.Dir(dir)
	}
	sel.source = "folder:" + dir
	// Only the folder's own page sits at level 1.
	if own := sel.entries[0]; own.Section == "" && own.Level == 1 {
		sel.head, sel.title = own.Place, own.Title
		return snap.partial(ctx, sel)
	}
	name := []rune(strings.NewReplacer("-", " ", "_", " ").Replace(path.Base(dir)))
	name[0] = unicode.ToUpper(name[0])
	sel.title = string(name)
	return nil
}

// pdfGuide reads the guide on page g. Its paths are relative to the language
// folder it is in; a guide in none is read in the language asked for, else in the
// default one. A page the guide names that does not exist is left out.
func (s *server) pdfGuide(ctx context.Context, snap *pdfSnapshot, sel *pdfSelection, g *wikitree.Page, lang string) error {
	root, pathLang := s.languageFolder(sel.head)
	if langs := languagesOf(s.scope); root == "" && len(langs.Codes) > 0 {
		code := langs.Codes[0]
		if lang != "" {
			code = lang
		}
		root, pathLang = langs.Folder(path.Join(langs.Dir, code) + "/")
	}
	sel.root = root
	if lang == "" {
		lang = pathLang
	}
	var files []string
	for file := range snap.versions {
		if root == "" {
			files = append(files, file)
		} else if rel, ok := strings.CutPrefix(file, root+"/"); ok {
			files = append(files, rel)
		}
	}
	// Problems are wiki.validate's to report: printing leaves those pages out.
	guide, _ := manifest.Parse(g.Body)
	sel.entries, _ = guide.Resolve(lang, files)
	return snap.fill(ctx, sel)
}

// pdfGuideFile reads a guide that is a file of its own (guides.go) in a language: the
// text of its front page, if it has any, then the pages it names.
func (s *server) pdfGuideFile(ctx context.Context, snap *pdfSnapshot, sel *pdfSelection, file, lang string) error {
	if _, ok := snap.versions[file]; !ok || checkRelPath(file) != nil {
		return errPDFNotFound
	}
	var all []string
	for f := range snap.versions {
		if wikitree.IsPage(f) {
			all = append(all, f)
		}
	}
	slices.Sort(all)
	read := func(f string) ([]byte, bool) {
		if _, ok := snap.versions[f]; !ok {
			return nil, false
		}
		raw, err := snap.read(ctx, f)
		if err != nil {
			log.Printf("wiki: pdf: read %s: %v", f, err)
		}
		return raw, err == nil
	}
	l := languagesOf(s.scope)
	g := guideAt(l, file, pickLanguage(l, lang), all, read)
	sel.source, sel.root, sel.lang = "guide:"+file, g.root, g.lang
	sel.entries, _ = g.Resolve(g.lang, g.files)
	if own := g.frontPage(file, all); own != "" {
		p, err := snap.page(ctx, own)
		if err != nil {
			return pdfFailed("read "+own, err)
		}
		sel.head, sel.title = own, p.DisplayTitle()
		if err := snap.partial(ctx, sel); err != nil {
			return err
		}
		sel.entries = slices.Insert(sel.entries, 0, pdf.Entry{Level: 1, Place: placeFrom(g.root, own)})
	} else {
		at := func(f string) *wikitree.Page {
			p, err := snap.page(ctx, f)
			if err != nil {
				return &wikitree.Page{Slug: strings.TrimSuffix(f, ".md")}
			}
			return p
		}
		sel.title = guideTitle(l, file, all, at, read)
	}
	return snap.fill(ctx, sel)
}

// partial reads from the document's own page whether a print may leave parts out.
func (sn *pdfSnapshot) partial(ctx context.Context, sel *pdfSelection) error {
	raw, err := sn.read(ctx, sel.head)
	if err != nil {
		return pdfFailed("read "+sel.head, err)
	}
	sel.partialAllowed, _ = pdfFrontMatter(raw)
	return nil
}

// placeFrom is file as a path relative to the folder root.
func placeFrom(root, file string) string {
	if root == "" {
		return file
	}
	if rel, ok := strings.CutPrefix(file, root+"/"); ok {
		return rel
	}
	return strings.Repeat("../", strings.Count(root, "/")+1) + file
}

// fill puts the titles and texts of their pages into sel's entries.
func (snap *pdfSnapshot) fill(ctx context.Context, sel *pdfSelection) error {
	for i := range sel.entries {
		e := &sel.entries[i]
		place := e.Place
		if e.Section != "" {
			place = e.Intro
		}
		if place == "" {
			continue
		}
		p, err := snap.page(ctx, path.Join(sel.root, place))
		if err != nil {
			return pdfFailed("read "+place, err)
		}
		e.Title, e.Markdown = pdfTitle(p), string(p.Body)
	}
	withoutDecks(sel.entries)
	return nil
}

// languageFolder is the configured language folder file is in and its
// language code, both "" when it is in none.
func (s *server) languageFolder(file string) (folder, lang string) {
	return languagesOf(s.scope).Folder(file)
}

// languagesOf is what the configured language folders mean for links.
//
// **Ensures:** the default language is the first code.
func languagesOf(sc sign.Scope) validate.Languages {
	dir := strings.Trim(sc.ContentDir, "/")
	if dir == "." {
		dir = ""
	}
	return validate.Languages{Dir: dir, Codes: sc.Languages}
}

// pdfTitle is a page's front-matter title, else its first heading, else its
// file name.
func pdfTitle(p *wikitree.Page) string {
	if p.Deck != nil {
		return p.DisplayTitle()
	}
	if t := strings.TrimSpace(p.Meta.Title); t != "" {
		return t
	}
	for line := range strings.Lines(string(p.Body)) {
		if t, ok := strings.CutPrefix(line, "# "); ok && strings.TrimSpace(t) != "" {
			return strings.TrimSpace(t)
		}
	}
	return path.Base(p.Slug)
}

// pdfFrontMatter reads the two front-matter keys only printing uses.
func pdfFrontMatter(raw []byte) (partial bool, footer string) {
	parts, ok := frontmatter.Split(raw)
	if !ok {
		return false, ""
	}
	var keys struct {
		Partial any `yaml:"partial"`
		Footer  any `yaml:"footer"`
	}
	if err := yaml.Unmarshal([]byte(parts.Block), &keys); err != nil {
		return false, ""
	}
	footer, _ = keys.Footer.(string)
	return keys.Partial == true, strings.TrimSpace(footer)
}

// pdfDocument is the document without what only drawing needs (pdfFill): the
// cover facts and the footer come from the document's own page.
func (s *server) pdfDocument(ctx context.Context, snap *pdfSnapshot, sel *pdfSelection, pages []pdf.Page) (pdf.Document, error) {
	brand, err := s.pdfBrand(sel.lang)
	if err != nil {
		return pdf.Document{}, pdfFailed("brand", err)
	}
	// The document's own words are chosen by language, not by region.
	language, _, _ := strings.Cut(strings.ReplaceAll(strings.ToLower(sel.lang), "_", "-"), "-")
	doc := pdf.Document{
		Title:    sel.title,
		Language: language,
		Brand:    brand,
		Draft:    snap.draft != "",
		Pages:    pages,
		Deck:     sel.deck,
	}
	if sel.head == "" {
		return doc, nil
	}
	p, err := snap.page(ctx, sel.head)
	if err != nil {
		return doc, pdfFailed("read "+sel.head, err)
	}
	raw, err := snap.read(ctx, sel.head)
	if err != nil {
		return doc, pdfFailed("read "+sel.head, err)
	}
	words := pdf.CoverWordsFor(language)
	doc.Description = p.Meta.Description
	if _, footer := pdfFrontMatter(raw); footer != "" {
		doc.Brand.Confidential = footer
	}
	if p.Meta.Version != "" {
		doc.Facts = append(doc.Facts, pdf.Fact{Label: words.Version, Value: p.Meta.Version})
	}
	if !doc.Draft {
		signed, err := pdfSignatures(raw)
		if err != nil {
			return doc, pdfFailed("signatures of "+sel.head, err)
		}
		if latest := latestSignature(signed); latest != "" {
			doc.Facts = append(doc.Facts, pdf.Fact{Label: words.Approved, Value: latest})
			doc.Year, _ = strconv.Atoi(latest[:min(4, len(latest))])
		}
	}
	if p.Meta.Owner != "" {
		doc.Facts = append(doc.Facts, pdf.Fact{Label: words.Owner, Value: p.Meta.Owner})
	}
	return doc, nil
}

// pdfFill adds the signatures of published pages, the pictures and, when no
// signature dated the document, the year of its latest commit.
func (s *server) pdfFill(ctx context.Context, snap *pdfSnapshot, sel *pdfSelection, doc *pdf.Document, now time.Time) error {
	if !doc.Draft {
		for i := range doc.Pages {
			if doc.Pages[i].Place == "" {
				continue
			}
			file := path.Join(sel.root, doc.Pages[i].Place)
			raw, err := snap.read(ctx, file)
			if err != nil {
				return pdfFailed("read "+file, err)
			}
			if doc.Pages[i].Signed, err = pdfSignatures(raw); err != nil {
				return pdfFailed("signatures of "+file, err)
			}
		}
	}
	if doc.Images = pdfPictures(ctx, snap, sel.root, doc.Pages); doc.Deck != "" {
		doc.Images = deckPictures(ctx, snap, sel.head, doc.Deck)
	}
	if doc.Year != 0 {
		return nil
	}
	var files []string
	if sel.head != "" {
		files = append(files, sel.head)
	}
	for _, pg := range doc.Pages {
		if pg.Place != "" {
			files = append(files, path.Join(sel.root, pg.Place))
		}
	}
	commits, hasHistory := backend.As[backend.Versions](snap.store, backend.CapVersions)
	for _, file := range files {
		if doc.Year >= now.Year() || !hasHistory {
			break
		}
		history, err := commits.History(ctx, snap.draft, file, 1)
		if err != nil {
			log.Printf("wiki: pdf: history of %s: %v", file, err)
			continue
		}
		if len(history) > 0 && len(history[0].Date) >= 4 {
			year, _ := strconv.Atoi(history[0].Date[:4])
			doc.Year = max(doc.Year, year)
		}
	}
	return nil
}

// pdfSignatures is the signatures recorded on a page, dated by day.
func pdfSignatures(raw []byte) ([]pdf.Signature, error) {
	entries, err := sign.ReadSigned(raw)
	if err != nil {
		return nil, err
	}
	var out []pdf.Signature
	for _, e := range entries {
		date := e.SignedAt
		if t, err := time.Parse(time.RFC3339, e.SignedAt); err == nil {
			date = t.Format(time.DateOnly)
		}
		out = append(out, pdf.Signature{Name: e.Name, Title: e.Title, Meaning: e.Meaning, Date: date})
	}
	return out, nil
}

// latestSignature is the latest date among signatures, "" for none.
func latestSignature(signed []pdf.Signature) string {
	latest := ""
	for _, sig := range signed {
		latest = max(latest, sig.Date)
	}
	return latest
}

// pdfPictures reads the pictures the pages show from the snapshot, by the
// address written in the markdown. Where two pages write one address for
// different files, the later page's address is rewritten. A picture that
// cannot be read is left to print its alternative text.
func pdfPictures(ctx context.Context, snap *pdfSnapshot, root string, pages []pdf.Page) map[string][]byte {
	out := map[string][]byte{}
	files := map[string]string{} // address → file
	for i := range pages {
		pg := &pages[i]
		if pg.Place == "" {
			continue
		}
		for _, written := range imageDestinations(pg.Markdown) {
			file, err := images.ResolveRef(path.Join(root, pg.Place), written)
			if err != nil {
				continue // not a file of the repository
			}
			address := written
			if other, ok := files[address]; ok && other != file {
				address = "/_repo/" + file
				pg.Markdown = strings.NewReplacer(
					"]("+written+")", "]("+address+")",
					"]("+written+" ", "]("+address+" ",
					"]: "+written, "]: "+address,
				).Replace(pg.Markdown)
			}
			if _, ok := files[address]; ok {
				continue
			}
			files[address] = file
			data, err := snap.read(ctx, file)
			if err != nil {
				log.Printf("wiki: pdf: picture %s: %v", file, err)
				continue
			}
			if len(data) <= images.MaxBytes {
				out[address] = data
			}
		}
	}
	return out
}

// imageDestinations is the address of every picture markdown shows.
func imageDestinations(markdown string) []string {
	var out []string
	doc := goldmark.DefaultParser().Parse(text.NewReader([]byte(markdown)))
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if img, ok := n.(*ast.Image); ok && entering {
			out = append(out, string(img.Destination))
		}
		return ast.WalkContinue, nil
	})
	return out
}

// pdfBrand is the configured brand with its confidentiality line in lang.
func (s *server) pdfBrand(lang string) (pdf.Brand, error) {
	b := s.brand
	out := pdf.Brand{
		Name: b.Name, LegalName: b.LegalName, Website: b.Website,
		Confidential: b.Confidential(lang), Cover: b.Cover, Accent: b.Accent,
	}
	encode := func(img image.Image) ([]byte, error) {
		if img == nil {
			return nil, nil
		}
		var buf bytes.Buffer
		err := png.Encode(&buf, img)
		return buf.Bytes(), err
	}
	var err, markErr error
	out.Logo, err = encode(b.Logo)
	out.Mark, markErr = encode(b.Mark)
	return out, errors.Join(err, markErr)
}

// storedPDFSize is the page count and size of a PDF already in group's
// storage, read from the file when this process did not store it.
func (s *server) storedPDFSize(ctx context.Context, group, id string) (pdfSize, error) {
	if size, ok := s.pdfSizes.Load(group + "\x00" + id); ok {
		return size.(pdfSize), nil
	}
	if s.files == nil {
		return pdfSize{}, errors.New("no file storage")
	}
	meta, err := s.files.meta(ctx, id)
	if err != nil {
		return pdfSize{}, err
	}
	data, err := s.files.fetch(ctx, id, meta.size)
	if err != nil {
		return pdfSize{}, err
	}
	size := pdfSize{pages: countPDFPages(data), bytes: len(data)}
	s.pdfSizes.Store(group+"\x00"+id, size)
	return size, nil
}

// countPDFPages counts the page objects of a PDF glimmer wrote.
func countPDFPages(data []byte) int {
	return bytes.Count(data, []byte("/Type /Page /Parent "))
}

// pdfName is the file name offered for a document titled title.
func pdfName(title string) string {
	name := strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`/\:*?"<>|`, r) {
			return '-'
		}
		return r
	}, title))
	if name == "" {
		name = "document"
	}
	return name + ".pdf"
}

// pdfStorageName is the name a whole document is stored under: a hash of
// everything that decides its bytes.
func pdfStorageName(commit, draft string, paths, excludes []string, lang, brandHash, glimmerVersion, glimmerSum string) string {
	// Strings and string slices always marshal.
	key, _ := json.Marshal([]any{commit, draft, paths, excludes, lang, brandHash, glimmerVersion, glimmerSum})
	return fmt.Sprintf("%x.pdf", sha256.Sum256(key))
}

// glimmerModule is the version and sum of the glimmer module that draws.
func glimmerModule() (version, sum string) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "", ""
	}
	for _, m := range info.Deps {
		if m.Path != "github.com/ricochet2200/glimmer" {
			continue
		}
		if m.Replace != nil {
			m = m.Replace
		}
		return m.Version, m.Sum
	}
	return "", ""
}
