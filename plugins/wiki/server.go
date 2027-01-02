package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/brand"
	"example.com/omni-plugin-wiki/internal/frontmatter"
	"example.com/omni-plugin-wiki/internal/images"
	"example.com/omni-plugin-wiki/internal/pdf"
	"example.com/omni-plugin-wiki/internal/sign"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
	"example.com/omni/plugin/ask"
)

// server holds the shared state that the wiki plugin handlers operate on.
//
// **invariant:** pages is replaced whole, under mu, and never changed after; hashes mirrors the search index — slug → sha256 of what is indexed as last
// successfully written to the search plugin — so a reload retries any index
// or delete that failed (syncSearch un-records failures under mu).
// **invariant:** anything beyond reading is reached through the capability
// accessors (capability.go), so a handler whose store lacks one answers
// errNeeds. gitAt and val are nil unless the store has drafts, and main sets
// them together. Saves are validated whenever val is set, so on the git
// backend no save skips validation.
type server struct {
	// repo is the repository's name, "" for the first, and group its group, "" for
	// none (repositories.go).
	repo, group string

	src          backend.Store
	searchClient *searchClient // nil if WIKI_SEARCH_REPO_ID is "-"

	// callerBearer names the token a request made under ctx carries: the
	// delegated caller token under plugin.AsCaller, the plugin's own key
	// otherwise. main sets it to p.Client.Bearer. Nil makes wiki.search
	// refuse rather than send an unauthenticated request.
	callerBearer func(ctx context.Context) string

	// graph is omni's GraphQL API for what is asked as the caller
	// (wiki.access), and about who scheduled a publish. main sets p.Client. Nil
	// makes wiki.access an error.
	graph graphClient

	// improver has a model improve texts (improve.go). Nil when that is switched off.
	improver *improver

	// gitAt opens a store bound to a draft's worktree for draft-aware reads
	// and comments. Nil on a store without drafts.
	gitAt func(worktree string) (backend.Store, error)

	// files reads Files uploads for image saves. Nil when the plugin has no
	// Files access; image.save reports that instead of nil-dereferencing.
	files fileStore

	// uploads seals who may save which upload (image_upload.go).
	uploads uploadSeal
	// fetcher gets the pictures of other sites (image_import.go).
	fetcher images.Fetcher

	// pdfs stores drawn PDFs in a group's file storage.
	pdfs pdfStore

	// drawPDF draws a document; main sets pdf.Render, a child process. When it
	// is nil, wiki.pdf draws with that all the same, and a publish keeps no PDF
	// archive: only a server built by hand, as in a test, has none.
	drawPDF func(context.Context, pdf.Document) ([]byte, error)

	// pdfSizes holds the pdfSize of stored PDFs by group and file id.
	pdfSizes sync.Map

	// rulesPage is the path of the page wiki.check_text reads, "" for none.
	rulesPage string

	// brand is the configured brand for printed documents.
	brand brand.Brand

	// guideChangeLog has a publish ask for guides' change logs (changeLogGate).
	guideChangeLog bool

	// scope describes the repository's language folders.
	scope sign.Scope
	// changed remembers when files last changed (languages.go).
	changed changedTimes
	// notices mails about drafts (notify.go).
	notices notices

	// translations is what translating needs and remembers (translations.go).
	translations translating

	// sheets are the lists of questions that people have answered (sheet.go).
	sheets sheets

	// val answers wiki.validate and wiki.inbound and validates every save and
	// publish; it indexes links per tree commit. Nil on a store without
	// drafts, which cannot save.
	val *validate.Engine

	// checkCache holds the drafts list's error counts per draft.
	checkCache

	// reviewLocks holds the turns of review writes (review.go).
	reviewLocks
	// now is the clock reviews are stamped with; nil is time.Now.
	now func() time.Time

	// model answers for the tools that ask one (addition.go); main sets the chat
	// plugin (plugin/ask). With nil they say so.
	model ask.Model

	// signs is what the signature handlers need besides the repository.
	signs signing

	// schedules keeps the scheduled publishes; nil on a store without drafts.
	schedules scheduleStore
	// keepFeedback keeps what people say of a search (search_feedback.go).
	keepFeedback func(ctx context.Context, row feedbackRow) error
	// readFeedback reads the last of it as the caller (upkeep_rows.go).
	readFeedback func(ctx context.Context) ([]feedbackReport, error)

	// publish emits an ephemeral event (see events.go). main sets p.Publish;
	// nil publishes nothing.
	publish func(ctx context.Context, eventType string, payload any) error

	// reloadMu makes reloads take turns, so an older listing never replaces a
	// newer one that has already been announced. It guards head.
	reloadMu sync.Mutex
	// head is the commit the served pages were listed at, "" without commits.
	head string

	mu     sync.RWMutex
	pages  map[string]*wikitree.Page
	guides map[string]guideFile // of the same listing as pages, by path
	moved  *validate.Redirects  // of the same listing, nil without any
	hashes map[string]string    // slug → sha256 of about and Text
	// loaded reports whether any reload has ever succeeded. Until it is
	// true, tree and page report the waiting error instead of an empty
	// result that looks like a wiki with no pages.
	loaded bool
	// loadErr is the most recent initial-load failure, served by tree
	// and page while loaded is false.
	loadErr error
}

// reload rebuilds the in-memory page set from the content source, rebuilds the
// tree, and swaps the state in atomically. It is incremental (loadPages): a file
// whose List version is that of an already-loaded page is reused without
// re-downloading its bytes, so a reload only fetches new or changed
// files (the startup reload, with nothing cached, fetches everything). After
// the swap it kicks off async search indexing for changed or removed pages;
// a failed index or delete un-records that page's hash so the next reload
// retries it.
//
// When the served pages or the branch's commit differ from before, or this is
// the first successful load, it then announces wiki.changed for trunk. A
// failed reload changes and announces nothing.
func (s *server) reload() error {
	head, paths, changed, err := s.rebuild()
	if changed {
		s.announce("", head, paths)
	}
	return err
}

// rebuild is reload without the announcement. It reports the commit served,
// the paths of the pages that changed (none on the first load) and whether
// anything did.
func (s *server) rebuild() (head string, paths []string, changed bool, err error) {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()
	ctx := context.Background()

	// Read before the listing: what is served is then at least this commit.
	if v, ok := backend.As[backend.Versions](s.src, backend.CapVersions); ok {
		if h, herr := v.Head(ctx); herr == nil {
			head = h
		}
	}

	files, others, err := listAll(ctx, s.src)
	if err != nil {
		err = fmt.Errorf("wiki: list: %w", err)
		s.mu.Lock()
		if !s.loaded {
			s.loadErr = err
		}
		s.mu.Unlock()
		return "", nil, false, err
	}

	s.mu.RLock()
	prev, guides, first := s.pages, s.guides, !s.loaded
	s.mu.RUnlock()
	newPages, err := loadPages(ctx, s.src, files, prev, func(f backend.FileMeta, raw []byte) {
		// A file replaced since the listing is not the version listed.
		if s.val != nil && backend.BlobVersion(raw) == f.Version {
			s.val.Prime(f.Path, f.Version, raw)
		}
	})
	if err != nil {
		return "", nil, false, err
	}

	moved := loadRedirects(ctx, s.src, others)
	s.mu.Lock()
	s.moved = moved
	s.mu.Unlock()
	s.swap(newPages, loadGuides(ctx, s.src, others, guides))
	if !first {
		paths = changedPaths(prev, newPages)
	}
	changed = first || len(paths) > 0 || head != s.head
	s.head = head
	return head, paths, changed, nil
}

// buildWorktreePages parses every page and guide file of a draft. The draft's listing says
// which there are; the text of those that are the same file as a served page,
// under whatever path, comes from memory, so the cost is one listing and a read
// per page that differs from what is published. Nothing is kept: drafts are few
// and short-lived.
//
// **Ensures:** the draft's own pages and no others: one published since the
// draft began, or removed in it, is not among them.
func (s *server) buildWorktreePages(ctx context.Context, worktree string) (map[string]*wikitree.Page, map[string]guideFile, error) {
	src, err := s.draftSource(worktree)
	if err != nil {
		return nil, nil, err
	}
	files, others, err := listAll(ctx, src)
	if err != nil {
		return nil, nil, fmt.Errorf("wiki: list draft %s: %w", worktree, err)
	}
	s.mu.RLock()
	served, guides := s.pages, s.guides
	s.mu.RUnlock()
	pages, err := loadPages(ctx, src, files, served, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("wiki: read draft %s: %w", worktree, err)
	}
	return pages, loadGuides(ctx, src, others, guides), nil
}

// swap replaces the served page set atomically and kicks off search
// indexing for the delta. Shared by reload (default branch) after any
// write that lands there.
func (s *server) swap(newPages map[string]*wikitree.Page, guides map[string]guideFile) {
	newHashes := computeHashes(newPages)

	s.mu.Lock()
	// Snapshots for syncSearch, cloned inside the lock: the goroutine ranges
	// them unlocked while failed writes mutate s.hashes under mu.
	oldSnap, newSnap := maps.Clone(s.hashes), maps.Clone(newHashes)
	s.pages, s.guides = newPages, guides
	s.hashes = newHashes
	// Any successful reload counts as the first success — including an
	// event-driven one that lands while the startup retry loop is waiting.
	s.loaded = true
	s.loadErr = nil
	s.mu.Unlock()

	if s.searchClient != nil {
		go s.syncSearch(oldSnap, newSnap, newPages)
	}
}

// isLoaded reports whether any reload has ever succeeded.
func (s *server) isLoaded() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.loaded
}

// waitingErr reports the not-yet-loaded reason for tree and page: the most
// recent initial-load failure when there is one, otherwise a generic
// waiting message.
func (s *server) waitingErr() error {
	s.mu.RLock()
	loadErr := s.loadErr
	s.mu.RUnlock()
	if loadErr != nil {
		return fmt.Errorf("wiki: waiting for initial load: %v", loadErr)
	}
	return errors.New("wiki: waiting for initial load")
}

// initialRetryBackoff bounds the startup retry loop: it starts at base,
// doubles per attempt, and caps at max. Package vars (not consts) so tests
// can shrink them without waiting out the production delays.
var (
	initialRetryBase = 2 * time.Second
	initialRetryMax  = time.Minute
)

// retryInitialLoad keeps reloading until the first success, then stops —
// no polling once loaded. An event-driven reload that succeeds first also
// stops it: the loop checks loaded before every attempt. It logs once per
// distinct error, not once per attempt.
func (s *server) retryInitialLoad(ctx context.Context) {
	delay := initialRetryBase
	lastLogged := ""
	for {
		if s.isLoaded() {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if s.isLoaded() {
			return
		}
		if err := s.reload(); err != nil {
			if msg := err.Error(); msg != lastLogged {
				log.Printf("wiki plugin: initial load retry: %v — retrying", err)
				lastLogged = msg
			}
			delay *= 2
			if delay > initialRetryMax {
				delay = initialRetryMax
			}
			continue
		}
		s.mu.RLock()
		n := len(s.pages)
		s.mu.RUnlock()
		log.Printf("wiki plugin: loaded %d pages", n)
		return
	}
}

// catchUp reads the pages again, and goes on trying until that worked once: after a
// restart of omni this plugin may be back before the one that has the files.
func (s *server) catchUp(ctx context.Context) {
	lastLogged := ""
	for delay := initialRetryBase; ctx.Err() == nil; delay = min(2*delay, initialRetryMax) {
		err := s.reload()
		if err == nil {
			return
		}
		if msg := err.Error(); msg != lastLogged {
			log.Printf("wiki plugin: read what was published meanwhile: %v — retrying", err)
			lastLogged = msg
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

// --- handlers ----------------------------------------------------------------

// tree is wiki.tree: the menu of the published pages or of a draft (menu).
func (s *server) tree(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft         string `json:"draft"`
		IncludeHidden bool   `json:"include_hidden"`
		Lang          string `json:"lang"`
		Files         bool   `json:"files"`
		Data          bool   `json:"data"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
	}
	draft := strings.TrimSpace(req.Draft)
	var pages map[string]*wikitree.Page
	var guides map[string]guideFile
	if draft == "" {
		if !s.isLoaded() {
			return nil, s.waitingErr()
		}
		s.mu.RLock()
		pages, guides = s.pages, s.guides
		s.mu.RUnlock()
	} else {
		var err error
		if pages, guides, err = s.buildWorktreePages(ctx, draft); err != nil {
			return nil, err
		}
	}
	out := s.menu(pages, guides, menuOf{lang: req.Lang, files: req.Files, hidden: req.IncludeHidden || draft != ""})
	if req.Data {
		var err error
		if out.Data, err = s.dataPaths(ctx, draft); err != nil {
			return nil, err
		}
	}
	return json.Marshal(out)
}

// treeResponse is wiki.tree's answer. Root is the root folder page, beside the
// nodes rather than one of them so a client that draws only nodes is unchanged.
//
// Lang is the language the nodes are in and Languages are all the wiki has, the
// default first; both are absent in a wiki with one language.
type treeResponse struct {
	Nodes     []*wikitree.PageNode `json:"nodes"`
	Root      *wikitree.PageNode   `json:"root,omitempty"`
	Lang      string               `json:"lang,omitempty"`
	Languages []wikiLanguage       `json:"languages,omitempty"`
	// Data are the paths of the wiki's data files, when they were asked for.
	Data []string `json:"data,omitempty"`
}

// pageResponse is wiki.page's answer. Body is the page without front matter;
// Source is the whole file exactly as stored; FrontMatter is the raw block
// (delimiters included) or "". Version is the file's version (the git blob id
// of Source's bytes): send it back as base_version so a save is refused if the
// file changed meanwhile. Head is the commit the file was read at ("" when
// the version was read directly, or the backend reports none).
type pageResponse struct {
	Title       string `json:"title"`
	Body        string `json:"body"`
	Path        string `json:"path"`
	Source      string `json:"source"`
	FrontMatter string `json:"front_matter"`
	Version     string `json:"version"`
	Head        string `json:"head"`
	// Owner, DocVersion and Hidden read the front matter: owner, version (the
	// document's own, as written; Version above is the file's blob id) and
	// hidden/bookHidden.
	Owner      string `json:"owner"`
	DocVersion string `json:"doc_version"`
	Hidden     bool   `json:"hidden"`
}

func newPageResponse(p *wikitree.Page, raw []byte) pageResponse {
	parts, _ := frontmatter.Split(raw)
	return pageResponse{
		Title: p.Meta.Title, Body: string(p.Body), Path: p.Path,
		Source: string(raw), FrontMatter: parts.Block,
		Version: backend.BlobVersion(raw),
		Owner:   p.Meta.Owner, DocVersion: p.Meta.Version, Hidden: p.Meta.Hidden,
	}
}

// page serves one file. The file is named by path (`guides/setup.md`) or by
// slug (`guides/setup`, `guides/tour.ss`); with draft set it is read from that draft's worktree,
// so a page that exists only in the draft is found. With version it serves
// that exact blob instead (the base of a three-way merge); path or slug then
// only label the answer. With link it is the page that link leads to, as written
// in the page at from, by the rule the link check uses (validate.Site);
// path in the answer says which page that is, or the answer is only { moved }, the
// application's address that a redirect leads to. path may name a data file (dataPage).
func (s *server) page(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug    string `json:"slug"`
		Path    string `json:"path"`
		Draft   string `json:"draft"`
		Version string `json:"version"`
		Link    string `json:"link"`
		From    string `json:"from"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if req.Link != "" {
		if strings.TrimSpace(req.Slug+req.Path+req.Version) != "" {
			return nil, errors.New("wiki: a link names the page by itself: send no slug, path or version with it")
		}
		file, away, err := s.linkedPage(ctx, draft, req.From, req.Link)
		if err != nil {
			return nil, err
		}
		if away != "" {
			return json.Marshal(map[string]string{"moved": away})
		}
		req.Path = file
	}
	if file := strings.TrimSpace(req.Path); isDataFile(file) {
		return s.dataPage(ctx, draft, file, strings.TrimSpace(req.Version))
	}
	named := strings.TrimSpace(req.Slug) != "" || strings.TrimSpace(req.Path) != ""
	var path string
	if named {
		var err error
		if path, err = resolvePagePath(req.Slug, req.Path); err != nil {
			return nil, err
		}
	}
	if v := strings.TrimSpace(req.Version); v != "" {
		versions, err := s.versions()
		if err != nil {
			return nil, err
		}
		raw, err := versions.ReadVersion(ctx, v)
		if err != nil {
			return nil, fmt.Errorf("wiki: read version %s: %w", v, err)
		}
		p, err := wikitree.ParsePage(path, raw)
		if err != nil {
			return nil, err
		}
		return json.Marshal(newPageResponse(p, raw))
	}
	if draft == "" && !s.isLoaded() {
		return nil, s.waitingErr()
	}
	if !named {
		return nil, fmt.Errorf("wiki: slug or path is required")
	}
	slug := strings.TrimSuffix(path, ".md")
	store := s.src
	if draft == "" {
		s.mu.RLock()
		p := s.pages[slug]
		s.mu.RUnlock()
		if p == nil || p.Path != path {
			return nil, pageNotFound("wiki: page not found: %s", slug)
		}
	} else {
		var err error
		if store, err = s.draftSource(draft); err != nil {
			return nil, err
		}
	}
	raw, err := store.Read(ctx, path)
	if err != nil {
		if draft == "" {
			return nil, fmt.Errorf("wiki: read %s: %w", slug, err)
		}
		msg := fmt.Sprintf("wiki: page not found in draft %s: %s (%v)", draft, slug, err)
		if !absent(ctx, store, path) {
			return nil, errors.New(msg) // the read failed; nothing says the page is missing
		}
		return nil, pageNotFound("%s", msg)
	}
	p, err := wikitree.ParsePage(path, raw)
	if err != nil {
		return nil, err
	}
	resp := newPageResponse(p, raw)
	if v, ok := backend.As[backend.Versions](store, backend.CapVersions); ok {
		if head, err := v.Head(ctx); err == nil {
			resp.Head = head
		}
	}
	return json.Marshal(resp)
}

// linkedPage is the page a link written in the page at from leads to, in the
// published pages or a draft.
//
// The wiki's redirects count, and an address as a site generator writes it
// (validate.Site). away is the address of the application a redirect gives instead.
//
// **On a link that leads to no page:** NOT_FOUND.
func (s *server) linkedPage(ctx context.Context, draft, from, link string) (file, away string, err error) {
	from = strings.TrimSpace(from)
	if from != "" {
		if err := checkRelPath(from); err != nil {
			return "", "", err
		}
	}
	if isDataLink(link) {
		file, err := s.linkedData(ctx, draft, from, link)
		return file, "", err
	}
	var pages []string
	var moved *validate.Redirects
	if draft == "" {
		if !s.isLoaded() {
			return "", "", s.waitingErr()
		}
		s.mu.RLock()
		moved = s.moved
		for _, p := range s.pages {
			pages = append(pages, p.Path)
		}
		s.mu.RUnlock()
	} else {
		store, err := s.draftSource(draft)
		if err != nil {
			return "", "", err
		}
		files, others, err := listAll(ctx, store)
		if err != nil {
			return "", "", fmt.Errorf("wiki: list draft %s: %w", draft, err)
		}
		for _, f := range files {
			pages = append(pages, f.Path)
		}
		moved = loadRedirects(ctx, store, others)
	}
	file, away = validate.NewSite(languagesOf(s.scope), pages, moved).Resolve(from, strings.TrimSpace(link))
	if file == "" && away == "" {
		return "", "", pageNotFound("wiki: no page at %s", link)
	}
	return file, away, nil
}

func (s *server) refresh(_ context.Context, _ []byte) ([]byte, error) {
	if err := s.reload(); err != nil {
		return nil, err
	}
	return []byte(`{"ok":true}`), nil
}

// --- writes ------------------------------------------------------------------

// save is the single-file form of save_many, kept for callers that predate
// it (garnish's Wiki, MCP, agents). The page is named by slug or path; the
// write lands in draft ("" starts a new draft) and the answer is the draft id,
// so the caller rides it for subsequent saves, plus the file's new version
// and the commit.
//
// Exactly one of body or source must be sent. body is the page without front
// matter (as wiki.page returns it); the front matter of the file at
// base_version when given, else the current file (the draft's when draft is
// set, else the default branch), is re-attached byte for byte. source is the
// whole file; if that file has front matter and source has none the save is
// refused unless remove_front_matter is true.
//
// A save of a page that does not exist is refused unless base_version is
// sent as "" (the create form). When base_version is sent and the file has
// changed, the save is refused with a NOT_ALLOWED error (never an answer a
// client that predates statuses could take for success); callers that send no
// base_version are never refused for staleness.
//
// Like save_many, the save is validated first: one that adds a new error (a
// broken link, a missing title) is refused with a NOT_ALLOWED error naming
// the count and the first few, and nothing is written. Errors the page
// already had never block. A client that reads only errors therefore never
// marks a refused save as saved.
func (s *server) save(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug              string  `json:"slug"`
		Path              string  `json:"path"`
		Body              *string `json:"body"`
		Source            *string `json:"source"`
		RemoveFrontMatter bool    `json:"remove_front_matter"`
		BaseVersion       *string `json:"base_version"`
		Draft             string  `json:"draft"`
		Message           string  `json:"message"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Slug) == "" && strings.TrimSpace(req.Path) == "" {
		return nil, fmt.Errorf("wiki: slug is required")
	}
	path, err := resolvePagePath(req.Slug, req.Path)
	if err != nil {
		return nil, err
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		msg = "Update " + strings.TrimSuffix(path, ".md")
	}
	out, err := s.saveFiles(ctx, saveJob{
		draft:   strings.TrimSpace(req.Draft),
		message: msg,
		files: []fileSave{{
			path: path, body: req.Body, source: req.Source,
			removeFM: req.RemoveFrontMatter, base: req.BaseVersion,
		}},
	})
	if err != nil {
		return nil, err
	}
	switch out.Status {
	case statusStale:
		cur := ""
		if len(out.Stale) > 0 {
			cur = out.Stale[0].CurrentVersion
		}
		return nil, plugin.Refusef(plugin.CodeNotAllowed,
			"wiki: save %s: the page changed since it was opened (now %q); reload it and save again", path, cur)
	case statusMoved:
		return nil, plugin.Refusef(plugin.CodeNotAllowed,
			"wiki: save %s: the draft changed while saving; reload it and save again", path)
	case statusInvalid:
		return nil, plugin.Refusef(plugin.CodeNotAllowed,
			"wiki: save %s refused: %s; fix them and save again; nothing was saved", path, describeNewErrors(out.NewErrors))
	}
	return json.Marshal(struct {
		Draft   string `json:"draft"`
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}{out.Draft, out.Versions[path], out.Commit})
}

// --- drafts: see drafts.go -----------------------------------------------------

// draftSource opens a store bound to a draft worktree.
func (s *server) draftSource(draft string) (backend.Store, error) {
	if s.gitAt == nil {
		return nil, errNeeds(backend.CapDrafts)
	}
	return s.gitAt(draft)
}

// commentAuthor names a comment's author from the server-vouched identity,
// mirroring the git plugin's derivation without importing its main package.
func commentAuthor(ctx context.Context) string {
	id, ok := plugin.IdentityFromContext(ctx)
	if !ok {
		return "anonymous"
	}
	if id.Email != "" {
		return id.Email
	}
	if id.UserID != "" {
		return id.UserID
	}
	return "anonymous"
}

// historySource finds the store that reads path's log: the served tree on
// default, a draft worktree otherwise (where the page may exist only in the
// draft).
func (s *server) historySource(ctx context.Context, path, draft string) (backend.Store, error) {
	if isDataFile(path) {
		snap, err := s.filesAt(ctx, draft)
		if err != nil {
			return nil, err
		}
		if snap.Files()[path] == "" {
			return nil, pageNotFound("wiki: file not found: %s", path)
		}
		if draft == "" {
			return s.src, nil
		}
		return s.draftSource(draft)
	}
	slug := strings.TrimSuffix(path, ".md")
	if draft == "" {
		s.mu.RLock()
		p := s.pages[slug]
		s.mu.RUnlock()
		if p == nil || p.Path != path {
			return nil, pageNotFound("wiki: page not found: %s", slug)
		}
		return s.src, nil
	}
	src, err := s.draftSource(draft)
	if err != nil {
		return nil, err
	}
	files, err := src.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("wiki: list draft %s: %w", draft, err)
	}
	for _, f := range files {
		if f.Path == path {
			return src, nil
		}
	}
	return nil, pageNotFound("wiki: page not found in draft %s: %s", draft, slug)
}

// pageNotFound is the refusal for a page that does not exist: code NOT_FOUND,
// which a client tests instead of the message.
func pageNotFound(format string, args ...any) error {
	return plugin.Refusef(plugin.CodeNotFound, format, args...)
}

// absent reports whether store lists its files and path is not among them. A
// store that cannot be listed (an unknown draft, a git failure) reports false.
func absent(ctx context.Context, store backend.Store, path string) bool {
	files, err := store.List(ctx)
	return err == nil && !slices.ContainsFunc(files, func(f backend.FileMeta) bool { return f.Path == path })
}

// --- search indexing ---------------------------------------------------------

// syncSearch pushes changed pages to the search plugin and deletes removed
// ones. A failed write is un-recorded from s.hashes (markUnindexed /
// markUndeleted) so the next reload retries it instead of treating the doc
// as synced.
func (s *server) syncSearch(old, new map[string]string, pages map[string]*wikitree.Page) {
	ctx := context.Background()

	if err := s.searchClient.ensureRepo(ctx); err != nil {
		log.Printf("wiki: search repo register: %v", err)
	}

	for slug, hash := range new {
		if old[slug] == hash {
			continue
		}
		p := pages[slug]
		if err := s.searchClient.index(ctx, slug, about(p), string(p.Text())); err != nil {
			log.Printf("wiki: search index %s: %v", slug, err)
			s.markUnindexed(slug, hash)
		}
	}

	for slug, hash := range old {
		if _, ok := new[slug]; !ok {
			if err := s.searchClient.delete(ctx, slug); err != nil {
				log.Printf("wiki: search delete %s: %v", slug, err)
				s.markUndeleted(slug, hash)
			}
		}
	}
}

// markUnindexed forgets slug's recorded hash after a failed index write, so
// the next reload sees the page as changed and retries. Guarded on the hash
// this attempt tried to write: a concurrent reload that re-hashed the page
// owns the retry for its own content.
func (s *server) markUnindexed(slug, hash string) {
	s.mu.Lock()
	if s.hashes[slug] == hash {
		delete(s.hashes, slug)
	}
	s.mu.Unlock()
}

// markUndeleted restores slug's hash after a failed search delete — the doc
// is still in the search index and the recorded state must say so, so the
// next reload retries the delete. Skipped when the page has reappeared (a
// newer reload owns the slug again).
func (s *server) markUndeleted(slug, hash string) {
	s.mu.Lock()
	if _, ok := s.hashes[slug]; !ok {
		s.hashes[slug] = hash
	}
	s.mu.Unlock()
}

// about is what the index is told of a page besides its text, and puts before each
// passage of it: the title and the description. A description says in a reader's words
// what the page is for, which its passages often do not.
func about(p *wikitree.Page) string {
	return strings.TrimSpace(p.Meta.Title + "\n" + p.Meta.Description)
}

func computeHashes(pages map[string]*wikitree.Page) map[string]string {
	h := make(map[string]string, len(pages))
	for slug, p := range pages {
		sum := sha256.Sum256(append([]byte(about(p)+"\x00"), p.Text()...))
		h[slug] = fmt.Sprintf("%x", sum)
	}
	return h
}

// --- search HTTP client ------------------------------------------------------

// searchClient makes fire-and-forget calls to the search plugin.
type searchClient struct {
	baseURL string
	repoID  string
	http    *http.Client
	// title, base and group are the repository's (of).
	title, base, group string
}

// of makes c the client of the repository cfg describes.
func (c *searchClient) of(cfg Config) {
	c.title, c.group = cfg.Title, cfg.GroupID
	if cfg.Name != "" {
		c.base = "/" + cfg.Name
		if c.title == "" {
			c.title = cfg.Name
		}
	}
}

func newSearchClient(omni *plugin.Client, repoID string) *searchClient {
	baseURL := omni.Endpoint()
	if idx := strings.Index(baseURL, "/query"); idx > 0 {
		baseURL = baseURL[:idx]
	}
	// Fall back: strip any path beyond scheme+host.
	if u := strings.SplitN(baseURL, "://", 2); len(u) == 2 {
		host := strings.SplitN(u[1], "/", 2)[0]
		baseURL = u[0] + "://" + host
	}
	return &searchClient{
		baseURL: baseURL,
		repoID:  repoID,
		http:    omni.HTTPClient(searchTimeout),
	}
}

func (c *searchClient) ensureRepo(ctx context.Context) error {
	title := c.title
	if title == "" {
		title = "Wiki"
	}
	repo := map[string]any{
		"repo_id":        c.repoID,
		"display_name":   title,
		"base_url":       c.base,
		"allowed_groups": []string{},
	}
	if c.group != "" {
		// Those may find a page who may read it. The group is what a search plugin
		// goes by that does not know read_grant: fewer people, never more.
		repo["allowed_groups"] = []string{c.group}
		repo["read_grant"] = map[string]any{"handler": "wiki.page", "group_id": c.group}
	}
	return c.call(ctx, "search.repo.register", repo, nil)
}

// index sends a page's text (Page.Text). A deck is split by its slides.
func (c *searchClient) index(ctx context.Context, slug, about, body string) error {
	sourceType := "markdown"
	if wikitree.IsDeck(slug) {
		sourceType = "slides"
	}
	return c.call(ctx, "search.index", map[string]any{
		"repo_id":             c.repoID,
		"doc_id":              slug,
		"source_type":         sourceType,
		"context_description": about,
		"content":             body,
		"metadata":            map[string]string{"path": slug},
	}, nil)
}

func (c *searchClient) delete(ctx context.Context, slug string) error {
	return c.call(ctx, "search.delete", map[string]any{
		"repo_id": c.repoID,
		"doc_id":  slug,
	}, nil)
}

// query runs one search.query against the search plugin. The caller decides
// whose principal runs it: bearer is the token the Authorization header
// carries, so a search on a person's behalf passes their delegated token and
// sees only what they may see.
func (c *searchClient) query(ctx context.Context, bearer string, body, result any) error {
	return c.callWith(ctx, bearer, "search.query", body, result)
}

func (c *searchClient) call(ctx context.Context, handler string, body, result any) error {
	return c.callWith(plugin.AsSelf(ctx), "", handler, body, result)
}

// searchError is an answer of the search plugin, or of omni in front of it, that is none.
type searchError struct {
	handler string
	status  int
	body    string
}

func (e *searchError) Error() string {
	return fmt.Sprintf("wiki: search %s: server %d: %s", e.handler, e.status, e.body)
}

// callWith posts one handler call to the search plugin under bearer, the token
// the Authorization header carries, or for "" the plugin's own current key.
func (c *searchClient) callWith(ctx context.Context, bearer, handler string, body, result any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("wiki: search call encode: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.baseURL+"/plugin/"+handler, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("wiki: search call build: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("wiki: search %s: %w", handler, err)
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return &searchError{handler, resp.StatusCode, strings.TrimSpace(string(payload))}
	}
	if result != nil {
		return json.Unmarshal(payload, result)
	}
	return nil
}
