package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"slices"
	"strings"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/frontmatter"
	"example.com/omni-plugin-wiki/internal/urlize"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"github.com/ricochet2200/glimmer/editors"
)

// Statuses of wiki.save_many's answer. A refusal the caller can act on is an
// answer with a status, not an error, because a plugin error carries no data.
const (
	statusSaved   = "saved"
	statusStale   = "stale"
	statusMoved   = "moved"
	statusInvalid = "invalid"
)

// maxSaveAttempts bounds a save whose draft moved between validation and
// commit: when the caller did not pin expect_head, the save re-reads,
// re-validates and commits once more; a second move answers moved.
const maxSaveAttempts = 2

// fileSave is one file of a save: a page written (created when its base is
// "") by body or by source.
type fileSave struct {
	path     string
	body     *string // the page without front matter; the base file's front matter is re-attached
	source   *string // the whole file
	removeFM bool
	// base is the version the caller read ("" = the file must not exist);
	// nil means the caller does not check.
	base *string
	// review is what the caller sent of the page's comments and suggestions, nil
	// for nothing, and reviewVersion the version of them they had read.
	review        *editors.Review
	reviewVersion string
	// movedFrom is the page this one was until now, "" for none; it is among the
	// save's deletes, and its review comes along.
	movedFrom string
}

// fileDelete is one page removed.
type fileDelete struct {
	path string
	base *string
}

// saveJob is everything one atomic save needs.
type saveJob struct {
	draft      string // "" starts a new draft
	draftName  string // new draft only
	message    string
	expectHead string // existing draft only
	files      []fileSave
	deletes    []fileDelete
	// keepErrors saves a change that causes errors and answers them, where a save
	// is else refused: for a change of several pages that is made one page at a
	// time, or for an earlier version put back. The publish gate holds the draft until they are gone. A changed
	// signed: key is refused all the same.
	keepErrors bool
}

// staleEntry is one file whose base_version no longer matches, in the wiki's
// field names.
type staleEntry struct {
	Path           string `json:"path"`
	BaseVersion    string `json:"base_version"`
	CurrentVersion string `json:"current_version"`
}

// saveOutcome is saveFiles' answer and wiki.save_many's response body.
type saveOutcome struct {
	Status   string            `json:"status"`
	Draft    string            `json:"draft"`
	Commit   string            `json:"commit,omitempty"`
	Created  bool              `json:"created,omitempty"`
	Pushed   bool              `json:"pushed,omitempty"`
	Versions map[string]string `json:"versions,omitempty"`
	Stale    []staleEntry      `json:"stale,omitempty"`
	Head     string            `json:"head,omitempty"`
	// NewErrors (invalid only) are the errors the change would cause.
	NewErrors []pathFinding `json:"new_errors,omitempty"`
	// Diagnostics (saved and invalid) are the findings of every page the
	// change touches, as wiki.validate's files; Counts totals them.
	Diagnostics []validate.FileResult `json:"diagnostics,omitempty"`
	Counts      *validate.Counts      `json:"counts,omitempty"`
	// Reviews (saved only) is the stored review of each page that sent one or was
	// moved. ReviewError says instead that the pages are saved and the reviews
	// are not.
	Reviews     map[string]reviewState `json:"reviews,omitempty"`
	ReviewError string                 `json:"review_error,omitempty"`
}

// saveMany is wiki.save_many: several page writes (creates and edits) and
// deletes as one atomic commit, with each file's base_version checked under
// the git plugin's lock. Nothing is written unless every check passes.
//
// Request:
//
//	{ draft?, draft_name?, message, expect_head?,
//	  files:   [{ path | slug, body | source, remove_front_matter?, base_version?,
//	              review?, review_version?, moved_from? }],
//	  deletes: [{ path | slug, base_version? }] }
//
// base_version is the `version` wiki.page answered ("" = the page must not
// exist, so a create). Without it the file is not checked, and a page that
// does not exist is refused. A path that ends in .manifest is a guide file, sent
// whole as source; it may be empty, and has no review. A page can be in a draft only: with draft set
// every file is read from, and committed to, that draft. With no draft the
// commit starts a new one, named after draft_name or the message.
//
// The change is validated before anything is written (see saveFiles): one
// that causes new errors anywhere, a delete's inbound links included, is
// refused. Errors already present never block. Touching a page's `signed:` key
// is a new error on it (checkSigned).
//
// A path may also be a data file's (isDataFile), sent as source: it is saved as it is,
// and a .json file that is not JSON is an error like a page's (checkData).
//
// review is the page's comments and suggestions, under the rules of
// wiki.review.write and checked with everything else before anything is
// written; moved_from is the page this one was until now, one of deletes, whose
// review comes along. The review of a deleted page goes with it. Reviews are
// kept in the draft's details, so they are written after the pages are
// committed, together: when that fails the pages are saved all the same, and
// the answer has review_error in place of reviews (saveReviews).
//
// Answers (always success): {status:"saved", draft, commit, created, pushed,
// versions, diagnostics, counts, reviews?: {path: {version, review}},
// review_error?}, {status:"invalid", draft, head, new_errors,
// diagnostics, counts} (nothing written), {status:"stale", draft,
// stale:[{path, base_version, current_version}]} or {status:"moved", draft,
// head} (expect_head no longer the draft's head). Malformed requests and git
// failures are errors.
//
// **Requires:** message non-blank; at least one file or delete.
func (s *server) saveMany(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Draft      string `json:"draft"`
		DraftName  string `json:"draft_name"`
		Message    string `json:"message"`
		ExpectHead string `json:"expect_head"`
		Files      []struct {
			Path              string  `json:"path"`
			Slug              string  `json:"slug"`
			Body              *string `json:"body"`
			Source            *string `json:"source"`
			RemoveFrontMatter bool    `json:"remove_front_matter"`
			BaseVersion       *string `json:"base_version"`

			Review        json.RawMessage `json:"review"`
			ReviewVersion string          `json:"review_version"`
			MovedFrom     string          `json:"moved_from"`
		} `json:"files"`
		Deletes []struct {
			Path        string  `json:"path"`
			Slug        string  `json:"slug"`
			BaseVersion *string `json:"base_version"`
		} `json:"deletes"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	job := saveJob{
		draft:      strings.TrimSpace(req.Draft),
		draftName:  strings.TrimSpace(req.DraftName),
		message:    strings.TrimSpace(req.Message),
		expectHead: strings.TrimSpace(req.ExpectHead),
	}
	if job.message == "" {
		return nil, errors.New("wiki: save_many: message is required")
	}
	for i, f := range req.Files {
		// Refused as the archive before as a path that is no page.
		if p := strings.TrimSpace(f.Path); isArchived(p) {
			return nil, errArchiveSave(p)
		}
		p, err := resolveSavePath(f.Slug, f.Path)
		if err != nil {
			return nil, fmt.Errorf("wiki: save_many: file %d: %w", i, err)
		}
		save := fileSave{
			path: p, body: f.Body, source: f.Source,
			removeFM: f.RemoveFrontMatter, base: f.BaseVersion,
			reviewVersion: strings.TrimSpace(f.ReviewVersion),
		}
		if hasReview(f.Review) {
			if save.review, err = decodeReview(p, f.Review); err != nil {
				return nil, err
			}
		}
		if strings.TrimSpace(f.MovedFrom) != "" {
			if save.movedFrom, err = resolveSavePath("", f.MovedFrom); err != nil {
				return nil, fmt.Errorf("wiki: save_many: file %d: moved_from: %w", i, err)
			}
			if isDataFile(p) != isDataFile(save.movedFrom) {
				return nil, fmt.Errorf("wiki: save_many: file %d: moved_from: a page cannot become a data file, nor a data file a page", i)
			}
		}
		job.files = append(job.files, save)
	}
	for i, d := range req.Deletes {
		if p := strings.TrimSpace(d.Path); isArchived(p) {
			return nil, errArchiveSave(p)
		}
		p, err := resolveSavePath(d.Slug, d.Path)
		if err != nil {
			return nil, fmt.Errorf("wiki: save_many: delete %d: %w", i, err)
		}
		job.deletes = append(job.deletes, fileDelete{path: p, base: d.BaseVersion})
	}
	out, err := s.saveFiles(ctx, job)
	if err != nil {
		return nil, err
	}
	return json.Marshal(out)
}

// saveFiles validates a save and commits it: the state checked is exactly
// the state written.
//
// Order (decision 4, responsibility follows the change):
//  1. snapshot the draft (trunk for a new draft) at its head;
//  2. build every file's bytes and validate the change against that
//     snapshot (scope change: the touched pages plus every page linking into
//     a changed path, so a delete's inbound links count);
//  3. refuse with invalid if the change causes any new error, unless the
//     caller keeps them (saveJob.keepErrors), for the publish gate to hold;
//  4. commit through git.commit pinned to the snapshot: expect_head for an
//     existing draft, from for a new one. A draft that moved in between
//     answers moved, so nothing unvalidated is written;
//  5. write the pages' reviews to the draft's details (saveReviews).
//
// When the draft moved and the caller did not pin expect_head, the save
// starts over once from the new head (maxSaveAttempts).
//
// A draft that still holds a legacy comments file has it moved into its
// details first, and removed in this same commit (see saveOnce).
//
// **Requires:** job.message is non-blank.
// **Ensures:** with status "saved" every write and delete is in one commit,
// that commit's tree was validated, and the served tree has been reloaded;
// with "invalid", "stale" or "moved" nothing was written.
// **On error:** a malformed file (empty, both body and source, a front-matter
// guard, a missing page without base_version "", the same path twice), an
// unreadable base, an unknown draft, a store that cannot commit, or any git
// failure.
//
// **invariant:** when s.val is set (the git backend) no commit leaves here
// without a validation of the same bytes against the commit it is pinned to.
func (s *server) saveFiles(ctx context.Context, job saveJob) (saveOutcome, error) {
	if len(job.files)+len(job.deletes) == 0 {
		return saveOutcome{}, errors.New("wiki: save: no files to save or delete")
	}
	seen := map[string]bool{}
	for _, f := range job.files {
		if seen[f.path] {
			return saveOutcome{}, fmt.Errorf("wiki: save: %s appears more than once", f.path)
		}
		if isArchived(f.path) {
			return saveOutcome{}, errArchiveSave(f.path)
		}
		seen[f.path] = true
	}
	for _, d := range job.deletes {
		if seen[d.path] {
			return saveOutcome{}, fmt.Errorf("wiki: save: %s appears more than once", d.path)
		}
		if isArchived(d.path) {
			return saveOutcome{}, errArchiveSave(d.path)
		}
		seen[d.path] = true
	}
	moved := map[string]bool{}
	for _, f := range job.files {
		if f.movedFrom == "" {
			continue
		}
		if !slices.ContainsFunc(job.deletes, func(d fileDelete) bool { return d.path == f.movedFrom }) {
			return saveOutcome{}, fmt.Errorf("wiki: save %s: moved_from %s must be one of the deletes", f.path, f.movedFrom)
		}
		if moved[f.movedFrom] {
			return saveOutcome{}, fmt.Errorf("wiki: save: two files are moved from %s", f.movedFrom)
		}
		moved[f.movedFrom] = true
	}
	if _, err := s.committer(); err != nil {
		return saveOutcome{}, err
	}
	for attempt := 1; ; attempt++ {
		out, err := s.saveOnce(ctx, job)
		if err != nil || job.draft == "" || attempt >= maxSaveAttempts {
			return out, err
		}
		// Start over when the draft moved (and the caller did not pin it), or
		// when the only stale file was the legacy comments file, which the
		// caller never named (see saveOnce).
		moved := out.Status == statusMoved && job.expectHead == ""
		legacyOnly := out.Status == statusStale && len(out.Stale) == 0
		if !moved && !legacyOnly {
			return out, err
		}
	}
}

// saveOnce is one validate-then-commit pass of saveFiles.
func (s *server) saveOnce(ctx context.Context, job saveJob) (saveOutcome, error) {
	var snap *validate.Snapshot
	if s.val != nil {
		var err error
		if snap, err = s.val.Snapshot(ctx, job.draft); err != nil {
			if job.draft == "" {
				return saveOutcome{}, fmt.Errorf("wiki: save: read the published pages: %w", err)
			}
			return saveOutcome{}, fmt.Errorf("wiki: save: read draft %s: %w", job.draft, err)
		}
		if job.draft != "" && job.expectHead != "" && snap.Head != job.expectHead {
			return saveOutcome{Status: statusMoved, Draft: job.draft, Head: snap.Head}, nil
		}
	}
	var ops []backend.CommitOp
	overlay := map[string]string{}
	var removed []string
	for _, f := range job.files {
		content, err := s.fileContent(ctx, job.draft, f)
		if err != nil {
			return saveOutcome{}, err
		}
		overlay[f.path] = string(content)
		ops = append(ops, backend.CommitOp{Op: backend.OpWrite, Path: f.path, Content: content, Base: f.base})
	}
	for _, d := range job.deletes {
		removed = append(removed, d.path)
		ops = append(ops, backend.CommitOp{Op: backend.OpRemove, Path: d.path, Base: d.base})
	}
	// A draft that still holds a legacy comments file: merge its comments
	// into the draft's details, then remove the file in this very commit,
	// checked against the version just read. The details are written first,
	// so a comment is never in neither place.
	legacy := draftCommentsPath(job.draft)
	if _, noFiles := s.draftFiles(); job.draft != "" && noFiles == nil {
		version, err := s.mergeLegacyComments(ctx, job.draft)
		if err != nil {
			return saveOutcome{}, fmt.Errorf("wiki: save: %w", err)
		}
		if version != "" {
			ops = append(ops, backend.CommitOp{Op: backend.OpRemove, Path: legacy, Base: &version})
		}
	}
	req := backend.CommitRequest{
		Worktree: job.draft, ExpectHead: job.expectHead, Message: job.message, Ops: ops,
	}
	if job.draft == "" {
		req.DraftName, req.ExpectHead = job.draftName, ""
	}
	var check validate.Result
	if snap != nil {
		check = checkChange(snap, overlay, removed)
		// A file sent with a base that is no longer the page's answers stale at
		// the commit; its signed key belongs to that older page.
		current := map[string]string{}
		for _, f := range job.files {
			if f.base == nil || *f.base == snap.Files()[f.path] {
				current[f.path] = overlay[f.path]
			}
		}
		if err := s.checkSigned(ctx, &check, snap, current); err != nil {
			return saveOutcome{}, fmt.Errorf("wiki: save: %w", err)
		}
		if err := s.checkData(ctx, &check, snap, snap, nil, overlay, nil); err != nil {
			return saveOutcome{}, fmt.Errorf("wiki: save: %w", err)
		}
		if refused(check, job.keepErrors) {
			return saveOutcome{
				Status: statusInvalid, Draft: job.draft, Head: snap.Head,
				NewErrors: newErrors(check), Diagnostics: check.Files, Counts: &check.Counts,
			}, nil
		}
		if job.draft == "" {
			req.From = snap.Head
		} else {
			req.ExpectHead = snap.Head
		}
	}
	var before map[string]string
	if snap != nil {
		before = snap.Files()
	}
	reviews, err := s.planSaveReviews(ctx, job, before)
	if err != nil {
		return saveOutcome{}, err
	}
	res, err := s.commit(ctx, req)
	if err != nil {
		return saveOutcome{}, fmt.Errorf("wiki: save: %w", err)
	}
	draft := res.Worktree
	if draft == "" {
		draft = job.draft
	}
	switch res.Status {
	case backend.StatusCommitted:
	case backend.StatusStale:
		out := saveOutcome{Status: statusStale, Draft: draft, Head: res.Head}
		for _, st := range res.Stale {
			if st.Path == legacy {
				continue // not the caller's file: it changed or was removed; saveFiles reads it again
			}
			out.Stale = append(out.Stale, staleEntry{Path: st.Path, BaseVersion: st.Base, CurrentVersion: st.Current})
		}
		return out, nil
	case backend.StatusMoved:
		return saveOutcome{Status: statusMoved, Draft: draft, Head: res.Head}, nil
	default:
		return saveOutcome{}, fmt.Errorf("wiki: save: the git plugin answered %q", res.Status)
	}
	// Refresh the served tree so the edit is visible without waiting for
	// the backend's change event. A reload failure must not fail the save
	// that already landed — it only delays visibility.
	if err := s.reload(); err != nil {
		log.Printf("wiki: reload after save: %v", err)
	}
	out := saveOutcome{
		Status: statusSaved, Draft: draft, Commit: res.Commit, Created: res.Created,
		Pushed: res.Pushed, Versions: res.Versions,
	}
	s.saveReviews(ctx, draft, reviews, &out)
	s.announce(draft, res.Commit, opPaths(req.Ops))
	if snap != nil {
		out.Diagnostics, out.Counts = check.Files, &check.Counts
	}
	return out, nil
}

// refused reports whether a save with this check is refused.
func refused(check validate.Result, keepErrors bool) bool {
	if !keepErrors {
		return check.Counts.NewErrors > 0
	}
	return slices.ContainsFunc(newErrors(check), func(f pathFinding) bool { return f.Code == codeSignedChanged })
}

// fileContent builds the bytes one file is written with, enforcing the
// front-matter rules: body saves re-attach the base file's front matter
// byte for byte, source saves may not silently drop it.
//
// The base file is the file at f.base when that is non-empty, nothing when
// f.base is "" (a create), and otherwise the file as it is now (the draft's
// when draft is set, else the default branch).
func (s *server) fileContent(ctx context.Context, draft string, f fileSave) ([]byte, error) {
	if isDataFile(f.path) {
		return s.dataContent(ctx, draft, f)
	}
	label := strings.TrimSuffix(f.path, ".md")
	if f.body != nil && f.source != nil {
		return nil, fmt.Errorf("wiki: save %s: send body or source, not both", label)
	}
	if f.body == nil && f.source == nil {
		return nil, fmt.Errorf("wiki: save %s: send body (page without front matter) or source (whole file)", label)
	}
	written := f.source
	if f.body != nil {
		written = f.body
	}
	if isGuide(f.path) {
		return s.guideContent(ctx, draft, f)
	}
	// The check covers the body itself, not the re-attached file, so a body
	// save cannot blank a page just because its front matter is non-empty.
	if strings.TrimSpace(*written) == "" {
		return nil, fmt.Errorf("wiki: save %s: body is empty", label)
	}
	current, err := s.baseFile(ctx, draft, f)
	if err != nil {
		return nil, err
	}
	cur, hasFM := frontmatter.Split(current)
	if f.body == nil {
		if _, srcHasFM := frontmatter.Split([]byte(*f.source)); hasFM && !srcHasFM && !f.removeFM {
			return nil, fmt.Errorf("wiki: save %s: source has no front matter but the page does; "+
				"include it, or set remove_front_matter to drop it", label)
		}
		return []byte(*f.source), nil
	}
	content := *f.body
	// The settings of a deck's first slide look like front matter.
	if _, bodyHasFM := frontmatter.Split([]byte(content)); hasFM && bodyHasFM && !wikitree.IsDeck(f.path) {
		return nil, fmt.Errorf("wiki: save %s: body starts with front matter; "+
			"send it as source, or send the page without front matter", label)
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
			content = cur.BOM + cur.Block + nl + cur.Gap + *f.body
		}
	}
	// Known ambiguity: with no front matter in the file, a body that
	// itself opens with a --- thematic break is written as is, and
	// reading it back may parse it as front matter.
	return []byte(content), nil
}

// baseFile returns the file a save is based on (see fileContent).
func (s *server) baseFile(ctx context.Context, draft string, f fileSave) ([]byte, error) {
	label := strings.TrimSuffix(f.path, ".md")
	if f.base != nil {
		if *f.base == "" {
			return nil, nil
		}
		versions, err := s.versions()
		if err != nil {
			return nil, err
		}
		raw, err := versions.ReadVersion(ctx, *f.base)
		if err != nil {
			return nil, fmt.Errorf("wiki: save %s: read base_version %s: %w", label, *f.base, err)
		}
		return raw, nil
	}
	if draft == "" {
		s.mu.RLock()
		p := s.pages[label]
		s.mu.RUnlock()
		if p == nil || p.Path != f.path {
			return nil, pageNotFound("wiki: page not found: %s (send base_version \"\" to create it)", label)
		}
		raw, err := s.src.Read(ctx, f.path)
		if err != nil {
			return nil, fmt.Errorf("wiki: save %s: read current file: %w", label, err)
		}
		return raw, nil
	}
	store, err := s.draftSource(draft)
	if err != nil {
		return nil, err
	}
	raw, err := store.Read(ctx, f.path)
	if err != nil {
		return nil, fmt.Errorf("wiki: save %s: read current file: %w", label, err)
	}
	return raw, nil
}

// --- paths -------------------------------------------------------------------

// resolvePagePath turns a request's slug or path into a clean page file
// path. path wins when both are sent; a slug is the path without `.md`, and the
// whole path of a deck.
//
// **Ensures:** the result is repo-relative with forward slashes, ends in
// `.md` or `.ss`, and has no empty, `.`, `..` or `.git` segment.
func resolvePagePath(slug, p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		slug = strings.TrimSpace(slug)
		if slug == "" {
			return "", errors.New("wiki: slug or path is required")
		}
		p = wikitree.File(slug)
	}
	if !wikitree.IsPage(p) {
		return "", fmt.Errorf("wiki: %q is not a page path (pages end in .md, decks of slides in .ss)", p)
	}
	if err := checkRelPath(p); err != nil {
		return "", err
	}
	return p, nil
}

// resolveSavePath is resolveFilePath for a write or a delete, which a guide file takes
// too.
func resolveSavePath(slug, p string) (string, error) {
	if p := strings.TrimSpace(p); isGuide(p) {
		return p, checkRelPath(p)
	}
	return resolveFilePath(slug, p)
}

// checkRelPath refuses a path that could leave the repo or touch git's own
// files.
func checkRelPath(p string) error {
	if strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") {
		return fmt.Errorf("wiki: %q is not a repo-relative path", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == ".git" {
			return fmt.Errorf("wiki: %q is not a valid path", p)
		}
	}
	return nil
}

// pagePath is wiki.page_path: the file path a new page gets from its title.
//
// Request: { folder?, title, folder_page?, deck?, draft? }. Answer: { path, slug }.
// The file name is the title's slug (see urlize.Slug) plus `.md`; with
// folder_page the title names a new folder and the path is
// `<folder>/<slug>/_index.md`. With deck the file is a deck of slides, ending in
// `.ss`, and the slug is its whole path. A path already used, in the draft or on the
// default branch, gets `-2`, `-3` and so on. Nothing is written.
//
// **Requires:** title non-blank; folder a clean repo-relative folder or "".
func (s *server) pagePath(ctx context.Context, body []byte) ([]byte, error) {
	var req struct {
		Folder     string `json:"folder"`
		Title      string `json:"title"`
		FolderPage bool   `json:"folder_page"`
		Deck       bool   `json:"deck"`
		Draft      string `json:"draft"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Title) == "" {
		return nil, errors.New("wiki: title is required")
	}
	folder := strings.Trim(strings.TrimSpace(req.Folder), "/")
	if folder != "" {
		if err := checkRelPath(folder); err != nil {
			return nil, err
		}
		folder = path.Clean(folder)
	}
	unique := urlize.Unique
	if req.Deck {
		unique = urlize.UniqueDeck
	}
	existing, err := s.existing(ctx, strings.TrimSpace(req.Draft))
	if err != nil {
		return nil, err
	}
	p, slug := unique(folder, req.Title, req.FolderPage, existing)
	return json.Marshal(struct {
		Path string `json:"path"`
		Slug string `json:"slug"`
	}{p, slug})
}

// existing are the paths that a new page must keep away from: of the published pages and
// of a draft's files.
func (s *server) existing(ctx context.Context, draft string) ([]string, error) {
	if !s.isLoaded() {
		return nil, s.waitingErr()
	}
	s.mu.RLock()
	existing := make([]string, 0, len(s.pages))
	for _, p := range s.pages {
		existing = append(existing, p.Path)
	}
	s.mu.RUnlock()
	if draft != "" {
		store, err := s.draftSource(draft)
		if err != nil {
			return nil, err
		}
		files, err := store.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("wiki: list draft %s: %w", draft, err)
		}
		for _, f := range files {
			existing = append(existing, f.Path)
		}
	}
	return existing, nil
}
