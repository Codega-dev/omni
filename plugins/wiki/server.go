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
	"strings"
	"sync"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/frontmatter"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// server holds the shared state that the wiki plugin handlers operate on.
//
// **invariant:** pages and root are always consistent (both updated together
// under mu); hashes mirrors the search index — slug → sha256(Body) as last
// successfully written to the search plugin — so a reload retries any index
// or delete that failed (syncSearch un-records failures under mu).
// **invariant:** gitAt is nil unless the git backend is configured; every
// draft handler reports "drafts require the git backend" instead of
// nil-dereferencing it.
type server struct {
	src          backend.ContentSource
	searchClient *searchClient // nil if WIKI_SEARCH_REPO_ID is "-"

	// gitAt opens a draft-capable source bound to worktree for draft-aware
	// reads and comments. Nil on the server backend.
	gitAt func(worktree string) (draftStore, error)

	// files reads Files uploads for image saves. Nil when the plugin has no
	// Files access; image.save reports that instead of nil-dereferencing.
	files fileStore

	// imgGit writes images into drafts. Nil on the server backend.
	imgGit imageGit

	mu     sync.RWMutex
	pages  map[string]*wikitree.Page
	root   []*wikitree.PageNode
	hashes map[string]string // slug → sha256(Body)
	// loaded reports whether any reload has ever succeeded. Until it is
	// true, tree and page report the waiting error instead of an empty
	// result that looks like a wiki with no pages.
	loaded bool
	// loadErr is the most recent initial-load failure, served by tree
	// and page while loaded is false.
	loadErr error
}

// reload rebuilds the in-memory page set from the content source, rebuilds the
// tree, and swaps the state in atomically. It is incremental: a file whose
// List version matches the version of the already-loaded page is reused
// without re-downloading its bytes, so a reload only fetches new or changed
// files (the startup reload, with nothing cached, fetches everything). After
// the swap it kicks off async search indexing for changed or removed pages;
// a failed index or delete un-records that page's hash so the next reload
// retries it.
func (s *server) reload() error {
	ctx := context.Background()

	files, err := s.src.List(ctx)
	if err != nil {
		err = fmt.Errorf("wiki: list: %w", err)
		s.mu.Lock()
		if !s.loaded {
			s.loadErr = err
		}
		s.mu.Unlock()
		return err
	}

	// Index the currently-loaded pages by path so unchanged files can be
	// reused. A blank version (backends that report none) never matches, so
	// those files always re-read.
	s.mu.RLock()
	prev := s.pages
	s.mu.RUnlock()
	prevByPath := make(map[string]*wikitree.Page, len(prev))
	for _, p := range prev {
		prevByPath[p.Path] = p
	}

	newPages := make(map[string]*wikitree.Page, len(files))
	for _, f := range files {
		if f.Version != "" {
			if cached, ok := prevByPath[f.Path]; ok && cached.Version == f.Version {
				newPages[cached.Slug] = cached
				continue
			}
		}
		raw, err := s.src.Read(ctx, f.Path)
		if err != nil {
			log.Printf("wiki: read %s: %v", f.Path, err)
			continue
		}
		p, err := wikitree.ParsePage(f.Path, raw)
		if err != nil {
			log.Printf("wiki: parse %s: %v", f.Path, err)
			continue
		}
		p.Version = f.Version
		newPages[p.Slug] = p
	}

	s.swap(newPages)
	return nil
}

// buildWorktreePages loads and parses every page visible in a draft
// worktree. Draft reads are on demand and uncached — drafts are few and
// short-lived, and caching would need invalidation against git.changed
// events the worktree never emits.
func (s *server) buildWorktreePages(ctx context.Context, worktree string) (map[string]*wikitree.Page, error) {
	if s.gitAt == nil {
		return nil, errors.New("wiki: drafts require the git backend")
	}
	src, err := s.gitAt(worktree)
	if err != nil {
		return nil, err
	}
	files, err := src.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("wiki: list draft %s: %w", worktree, err)
	}
	pages := make(map[string]*wikitree.Page, len(files))
	for _, f := range files {
		raw, err := src.Read(ctx, f.Path)
		if err != nil {
			log.Printf("wiki: read draft %s %s: %v", worktree, f.Path, err)
			continue
		}
		p, err := wikitree.ParsePage(f.Path, raw)
		if err != nil {
			log.Printf("wiki: parse draft %s %s: %v", worktree, f.Path, err)
			continue
		}
		pages[p.Slug] = p
	}
	return pages, nil
}

// swap replaces the served page set atomically and kicks off search
// indexing for the delta. Shared by reload (default branch) after any
// write that lands there.
func (s *server) swap(newPages map[string]*wikitree.Page) {
	newRoot := wikitree.BuildTree(newPages)
	newHashes := computeHashes(newPages)

	s.mu.Lock()
	// Snapshots for syncSearch, cloned inside the lock: the goroutine ranges
	// them unlocked while failed writes mutate s.hashes under mu.
	oldSnap, newSnap := maps.Clone(s.hashes), maps.Clone(newHashes)
	s.pages = newPages
	s.root = newRoot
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

// --- handlers ----------------------------------------------------------------

func (s *server) tree(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft string `json:"draft"`
	}
	if len(body) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(req.Draft) == "" {
		if !s.isLoaded() {
			return nil, s.waitingErr()
		}
		s.mu.RLock()
		root := s.root
		s.mu.RUnlock()
		return json.Marshal(struct {
			Nodes []*wikitree.PageNode `json:"nodes"`
		}{root})
	}
	pages, err := s.buildWorktreePages(ctx, strings.TrimSpace(req.Draft))
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Nodes []*wikitree.PageNode `json:"nodes"`
	}{wikitree.BuildTree(pages)})
}

// pageResponse is wiki.page's answer. Body is the page without front matter;
// Source is the whole file exactly as stored; FrontMatter is the raw block
// (delimiters included) or "".
type pageResponse struct {
	Title       string `json:"title"`
	Body        string `json:"body"`
	Path        string `json:"path"`
	Source      string `json:"source"`
	FrontMatter string `json:"front_matter"`
}

func newPageResponse(p *wikitree.Page, raw []byte) pageResponse {
	parts, _ := frontmatter.Split(raw)
	return pageResponse{
		Title: p.Meta.Title, Body: string(p.Body), Path: p.Path,
		Source: string(raw), FrontMatter: parts.Block,
	}
}

func (s *server) page(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug  string `json:"slug"`
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" && !s.isLoaded() {
		return nil, s.waitingErr()
	}
	if req.Slug == "" {
		return nil, fmt.Errorf("wiki: slug is required")
	}
	if draft == "" {
		s.mu.RLock()
		p := s.pages[req.Slug]
		s.mu.RUnlock()
		if p == nil {
			return nil, fmt.Errorf("wiki: page not found: %s", req.Slug)
		}
		raw, err := s.src.Read(ctx, p.Path)
		if err != nil {
			return nil, fmt.Errorf("wiki: read %s: %w", req.Slug, err)
		}
		return json.Marshal(newPageResponse(p, raw))
	}
	pages, err := s.buildWorktreePages(ctx, draft)
	if err != nil {
		return nil, err
	}
	p := pages[req.Slug]
	if p == nil {
		return nil, fmt.Errorf("wiki: page not found in draft %s: %s", req.Draft, req.Slug)
	}
	store, err := s.draftSource(draft)
	if err != nil {
		return nil, err
	}
	raw, err := store.Read(ctx, p.Path)
	if err != nil {
		return nil, fmt.Errorf("wiki: read %s in draft %s: %w", req.Slug, req.Draft, err)
	}
	return json.Marshal(newPageResponse(p, raw))
}

func (s *server) refresh(_ context.Context, _ []byte) ([]byte, error) {
	if err := s.reload(); err != nil {
		return nil, err
	}
	return []byte(`{"ok":true}`), nil
}

// --- writes ------------------------------------------------------------------

// save stores a page: slug resolves to its repo path and the write lands in
// draft ("" forks a new draft off default). It answers the resulting draft id
// so the caller rides it for subsequent saves to the same draft.
//
// Exactly one of body or source must be sent. body is the page without front
// matter (as wiki.page returns it); the current file's front matter, from the
// draft's worktree when draft is set, else the default branch, is re-attached
// byte for byte. source is the whole file; if the current file has front
// matter and source has none the save is refused unless remove_front_matter
// is true.
func (s *server) save(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug              string  `json:"slug"`
		Body              *string `json:"body"`
		Source            *string `json:"source"`
		RemoveFrontMatter bool    `json:"remove_front_matter"`
		Draft             string  `json:"draft"`
		Message           string  `json:"message"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Slug) == "" {
		return nil, fmt.Errorf("wiki: slug is required")
	}
	if req.Body != nil && req.Source != nil {
		return nil, fmt.Errorf("wiki: save %s: send body or source, not both", req.Slug)
	}
	if req.Body == nil && req.Source == nil {
		return nil, fmt.Errorf("wiki: save %s: send body (page without front matter) or source (whole file)", req.Slug)
	}
	written := req.Source
	if req.Body != nil {
		written = req.Body
	}
	// The check covers the body itself, not the re-attached file, so a body
	// save cannot blank a page just because its front matter is non-empty.
	if strings.TrimSpace(*written) == "" {
		return nil, fmt.Errorf("wiki: save %s: body is empty", req.Slug)
	}
	s.mu.RLock()
	p := s.pages[req.Slug]
	s.mu.RUnlock()
	if p == nil {
		return nil, fmt.Errorf("wiki: page not found: %s", req.Slug)
	}
	draftID := strings.TrimSpace(req.Draft)
	var current []byte
	var err error
	if draftID == "" {
		current, err = s.src.Read(ctx, p.Path)
	} else {
		var store draftStore
		if store, err = s.draftSource(draftID); err == nil {
			current, err = store.Read(ctx, p.Path)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("wiki: save %s: read current file: %w", req.Slug, err)
	}
	cur, hasFM := frontmatter.Split(current)
	var content string
	if req.Body != nil {
		content = *req.Body
		if _, bodyHasFM := frontmatter.Split([]byte(content)); hasFM && bodyHasFM {
			return nil, fmt.Errorf("wiki: save %s: body starts with front matter; "+
				"send it as source, or send the page without front matter", req.Slug)
		}
		if hasFM {
			content = cur.BOM + cur.Block + cur.Gap + content
			// A block with no newline after its closing --- would fuse with
			// the body; add one in the file's own line-ending style.
			if !strings.HasSuffix(cur.Block, "\n") {
				nl := "\n"
				if strings.Contains(cur.Block, "\r\n") {
					nl = "\r\n"
				}
				content = cur.BOM + cur.Block + nl + cur.Gap + *req.Body
			}
		}
		// Known ambiguity: with no front matter in the file, a body that
		// itself opens with a --- thematic break is written as is, and
		// reading it back may parse it as front matter.
	} else {
		content = *req.Source
		if _, srcHasFM := frontmatter.Split([]byte(content)); hasFM && !srcHasFM && !req.RemoveFrontMatter {
			return nil, fmt.Errorf("wiki: save %s: source has no front matter but the page does; "+
				"include it, or set remove_front_matter to drop it", req.Slug)
		}
	}
	// No front-matter validation beyond non-empty: Extract is intentionally
	// lenient and reload re-parses with the same parser, so anything saved
	// here loads back identically. Stricter checks (title, description)
	// belong to the validation milestone, enforced the same way on both
	// paths at once.
	msg := strings.TrimSpace(req.Message)
	if msg == "" {
		msg = "Update " + req.Slug
	}
	draft, err := s.src.Write(ctx, draftID, p.Path, []byte(content), msg)
	if errors.Is(err, backend.ErrNotSupported) {
		return nil, errors.New("wiki: saves require the git backend")
	}
	if err != nil {
		return nil, fmt.Errorf("wiki: save %s: %w", req.Slug, err)
	}
	// Refresh the served tree so the edit is visible without waiting for
	// the backend's change event. A reload failure must not fail the save
	// that already landed — it only delays visibility.
	if err := s.reload(); err != nil {
		log.Printf("wiki: reload after save %s: %v", req.Slug, err)
	}
	return json.Marshal(struct {
		Draft string `json:"draft"`
	}{draft})
}

// --- drafts ------------------------------------------------------------------

// draftsList answers every open draft. Touched pages are deliberately
// absent — they need a full worktree read each, so clients fetch them
// lazily per selected draft via draftPages.
func (s *server) draftsList(ctx context.Context, _ []byte) ([]byte, error) {
	drafts, err := s.src.ListDrafts(ctx)
	if errors.Is(err, backend.ErrNotSupported) {
		return nil, errors.New("wiki: drafts require the git backend")
	}
	if err != nil {
		return nil, fmt.Errorf("wiki: list drafts: %w", err)
	}
	type draftRow struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	rows := make([]draftRow, 0, len(drafts))
	for _, d := range drafts {
		rows = append(rows, draftRow{ID: d.ID, Name: d.Name})
	}
	return json.Marshal(struct {
		Drafts []draftRow `json:"drafts"`
	}{rows})
}

func (s *server) draftCreate(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Name) == "" {
		return nil, fmt.Errorf("wiki: draft name is required")
	}
	d, err := s.src.CreateDraft(ctx, strings.TrimSpace(req.Name))
	if errors.Is(err, backend.ErrNotSupported) {
		return nil, errors.New("wiki: drafts require the git backend")
	}
	if err != nil {
		return nil, fmt.Errorf("wiki: create draft: %w", err)
	}
	return json.Marshal(struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}{d.ID, d.Name})
}

func (s *server) draftPublish(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Draft) == "" {
		return nil, fmt.Errorf("wiki: draft is required")
	}
	if err := s.src.PublishDraft(ctx, strings.TrimSpace(req.Draft)); err != nil {
		if errors.Is(err, backend.ErrNotSupported) {
			return nil, errors.New("wiki: drafts require the git backend")
		}
		return nil, fmt.Errorf("wiki: publish draft %s: %w", req.Draft, err)
	}
	if err := s.reload(); err != nil {
		log.Printf("wiki: reload after publish %s: %v", req.Draft, err)
	}
	return []byte(`{"ok":true}`), nil
}

func (s *server) draftDiscard(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Draft) == "" {
		return nil, fmt.Errorf("wiki: draft is required")
	}
	if err := s.src.DiscardDraft(ctx, strings.TrimSpace(req.Draft)); err != nil {
		if errors.Is(err, backend.ErrNotSupported) {
			return nil, errors.New("wiki: drafts require the git backend")
		}
		return nil, fmt.Errorf("wiki: discard draft %s: %w", req.Draft, err)
	}
	return []byte(`{"ok":true}`), nil
}

// draftPages answers the slugs a draft touches: added, removed, or
// content-changed versus the served (default-branch) tree.
func (s *server) draftPages(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Draft) == "" {
		return nil, fmt.Errorf("wiki: draft is required")
	}
	worktree, err := s.buildWorktreePages(ctx, strings.TrimSpace(req.Draft))
	if err != nil {
		return nil, err
	}
	s.mu.RLock()
	base := s.pages
	s.mu.RUnlock()
	var touched []string
	for slug, p := range worktree {
		b, ok := base[slug]
		if !ok || string(b.Body) != string(p.Body) {
			touched = append(touched, slug)
		}
	}
	for slug := range base {
		if _, ok := worktree[slug]; !ok {
			touched = append(touched, slug)
		}
	}
	return json.Marshal(struct {
		Pages []string `json:"pages"`
	}{touched})
}

// draftCommentsPath is the comments file inside a draft worktree. It is
// JSON, never .md, so the tree builder never surfaces it as a page.
func draftCommentsPath(draft string) string {
	return "_drafts/" + draft + "/comments.json"
}

// draftComment records one human line on a draft.
type draftComment struct {
	Datetime string `json:"datetime"`
	Author   string `json:"author"`
	Comment  string `json:"comment"`
}

func (s *server) draftComments(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Draft) == "" {
		return nil, fmt.Errorf("wiki: draft is required")
	}
	comments, err := s.readDraftComments(ctx, strings.TrimSpace(req.Draft))
	if err != nil {
		return nil, err
	}
	return json.Marshal(struct {
		Comments []draftComment `json:"comments"`
	}{comments})
}

func (s *server) draftComment(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft   string `json:"draft"`
		Comment string `json:"comment"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	draft := strings.TrimSpace(req.Draft)
	if draft == "" {
		return nil, fmt.Errorf("wiki: draft is required")
	}
	if strings.TrimSpace(req.Comment) == "" {
		return nil, fmt.Errorf("wiki: comment is required")
	}
	comments, err := s.readDraftComments(ctx, draft)
	if err != nil {
		return nil, err
	}
	comments = append(comments, draftComment{
		Datetime: time.Now().UTC().Format(time.RFC3339),
		Author:   commentAuthor(ctx),
		Comment:  req.Comment,
	})
	raw, err := json.MarshalIndent(comments, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("wiki: encode comments: %w", err)
	}
	src, err := s.draftSource(draft)
	if err != nil {
		return nil, err
	}
	// The comment rides the backend write so authorship and errors flow
	// through the same path as page saves.
	if _, err := src.Write(ctx, draft, draftCommentsPath(draft), raw, "Comment on "+draft); err != nil {
		return nil, fmt.Errorf("wiki: write comments: %w", err)
	}
	return []byte(`{"ok":true}`), nil
}

// readDraftComments loads a draft's comment file; a missing file is an
// empty thread, not an error.
func (s *server) readDraftComments(ctx context.Context, draft string) ([]draftComment, error) {
	src, err := s.draftSource(draft)
	if err != nil {
		return nil, err
	}
	raw, err := src.Read(ctx, draftCommentsPath(draft))
	if err != nil {
		return []draftComment{}, nil
	}
	var comments []draftComment
	if err := json.Unmarshal(raw, &comments); err != nil {
		return nil, fmt.Errorf("wiki: decode comments: %w", err)
	}
	if comments == nil {
		comments = []draftComment{}
	}
	return comments, nil
}

// draftStore is the slice of the backend a draft worktree needs: list and
// read for previews and touched-page diffs, write for saves and comments,
// history for per-draft log reads.
// *backend.GitContentSource is the production implementation; tests
// substitute a fake.
type draftStore interface {
	List(ctx context.Context) ([]backend.FileMeta, error)
	Read(ctx context.Context, path string) ([]byte, error)
	Write(ctx context.Context, worktree, path string, content []byte, message string) (string, error)
	History(ctx context.Context, worktree, path string, limit int) ([]backend.HistoryEntry, error)
}

// imageGit is the slice of the git backend an image save needs: stat to see
// whether a name is taken and by which bytes, writeFile to commit an upload's
// bytes. *backend.GitContentSource is the production implementation; tests
// substitute a fake.
type imageGit interface {
	Stat(ctx context.Context, worktree, path string) (exists bool, sha256 string, err error)
	WriteFile(ctx context.Context, worktree, path, fileID, message string) (string, error)
}

// draftSource opens a draft-capable source bound to a draft worktree.
func (s *server) draftSource(draft string) (draftStore, error) {
	if s.gitAt == nil {
		return nil, errors.New("wiki: drafts require the git backend")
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

// history answers a page's commit log with per-commit diffs, newest
// first. Draft scopes the read to a draft worktree.
func (s *server) history(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Slug  string `json:"slug"`
		Draft string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Slug) == "" {
		return nil, fmt.Errorf("wiki: slug is required")
	}
	draft := strings.TrimSpace(req.Draft)
	path, store, err := s.historySource(ctx, req.Slug, draft)
	if err != nil {
		return nil, err
	}
	entries, err := store.History(ctx, draft, path, 25)
	if errors.Is(err, backend.ErrNotSupported) {
		return nil, errors.New("wiki: history requires the git backend")
	}
	if err != nil {
		return nil, fmt.Errorf("wiki: history %s: %w", req.Slug, err)
	}
	type row struct {
		Sha     string `json:"sha"`
		Date    string `json:"date"`
		Message string `json:"message"`
		Diff    string `json:"diff"`
	}
	rows := make([]row, 0, len(entries))
	for _, e := range entries {
		rows = append(rows, row{Sha: e.Sha, Date: e.Date, Message: e.Message, Diff: e.Diff})
	}
	return json.Marshal(struct {
		History []row `json:"history"`
	}{rows})
}

// historySource resolves a slug to its repo path and the store that reads
// it: the served tree on default, a draft worktree otherwise.
func (s *server) historySource(ctx context.Context, slug, draft string) (string, draftStore, error) {
	if draft == "" {
		s.mu.RLock()
		p := s.pages[slug]
		s.mu.RUnlock()
		if p == nil {
			return "", nil, fmt.Errorf("wiki: page not found: %s", slug)
		}
		return p.Path, s.src, nil
	}
	pages, err := s.buildWorktreePages(ctx, draft)
	if err != nil {
		return "", nil, err
	}
	p := pages[slug]
	if p == nil {
		return "", nil, fmt.Errorf("wiki: page not found in draft %s: %s", draft, slug)
	}
	src, err := s.draftSource(draft)
	if err != nil {
		return "", nil, err
	}
	return p.Path, src, nil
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
		if err := s.searchClient.index(ctx, slug, p.Meta.Title, string(p.Body)); err != nil {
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

func computeHashes(pages map[string]*wikitree.Page) map[string]string {
	h := make(map[string]string, len(pages))
	for slug, p := range pages {
		sum := sha256.Sum256(p.Body)
		h[slug] = fmt.Sprintf("%x", sum)
	}
	return h
}

// --- search HTTP client ------------------------------------------------------

// searchClient makes fire-and-forget calls to the search plugin.
type searchClient struct {
	baseURL string
	apiKey  string
	repoID  string
	http    *http.Client
}

func newSearchClient(omniEndpoint, apiKey, repoID string) *searchClient {
	baseURL := omniEndpoint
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
		apiKey:  apiKey,
		repoID:  repoID,
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *searchClient) ensureRepo(ctx context.Context) error {
	return c.call(ctx, "search.repo.register", map[string]any{
		"repo_id":        c.repoID,
		"display_name":   "Wiki",
		"base_url":       "",
		"allowed_groups": []string{},
	}, nil)
}

func (c *searchClient) index(ctx context.Context, slug, title, body string) error {
	return c.call(ctx, "search.index", map[string]any{
		"repo_id":             c.repoID,
		"doc_id":              slug,
		"source_type":         "markdown",
		"context_description": title,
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

func (c *searchClient) call(ctx context.Context, handler string, body, result any) error {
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
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("wiki: search %s: %w", handler, err)
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("wiki: search %s: server %d: %s",
			handler, resp.StatusCode, strings.TrimSpace(string(payload)))
	}
	if result != nil {
		return json.Unmarshal(payload, result)
	}
	return nil
}
