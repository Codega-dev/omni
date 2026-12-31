package gitrepo

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// DirEntry is one item returned by ReadDir.
type DirEntry struct {
	Name     string    `json:"name"`
	IsDir    bool      `json:"isDir"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

// ReadDir lists the immediate children of path in the given worktree. An
// empty path or "/" lists the root. The .git directory is always excluded.
func (r *Repo) ReadDir(worktree, path string) ([]DirEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir, err := r.checkWorktree(worktree)
	if err != nil {
		return nil, err
	}
	target := dir
	if path != "" && path != "/" {
		if target, err = readPath(dir, path); err != nil {
			return nil, err
		}
	}
	raw, err := os.ReadDir(target)
	if err != nil {
		return nil, fmt.Errorf("gitrepo: readdir %s: %w", path, err)
	}
	out := make([]DirEntry, 0, len(raw))
	for _, e := range raw {
		if e.Name() == ".git" {
			continue
		}
		info, _ := e.Info()
		var size int64
		var mod time.Time
		if info != nil {
			if !e.IsDir() {
				size = info.Size()
			}
			mod = info.ModTime()
		}
		out = append(out, DirEntry{Name: e.Name(), IsDir: e.IsDir(), Size: size, Modified: mod})
	}
	return out, nil
}

// Remove deletes path (a file, or a folder and everything under it) from a
// draft and commits and pushes, through Commit's shared path (one remove op,
// no base). Removing from the default branch is not allowed: create a draft
// first.
//
// **On error:** the default branch, an unknown draft, a missing path, or a
// failure Commit rolled back (nothing saved).
func (r *Repo) Remove(worktree, path, authorName, authorEmail string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if worktree == "" || worktree == r.defaultBranch {
		return fmt.Errorf("gitrepo: cannot remove from default branch; create a draft first")
	}
	_, err := r.commitLocked(CommitRequest{
		Worktree: worktree, Message: "Remove " + path,
		AuthorName: authorName, AuthorEmail: authorEmail,
		Ops: []CommitOp{{Op: OpRemove, Path: path}},
	}, false)
	return err
}

// Rename moves oldPath to newPath within a draft and commits and pushes,
// through Commit's shared path (the only caller allowed a rename op).
// Renaming in the default branch is not allowed.
//
// **On error:** the default branch, an unknown draft, a missing source or an
// existing destination, or a failure Commit rolled back (nothing saved).
func (r *Repo) Rename(worktree, oldPath, newPath, authorName, authorEmail string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if worktree == "" || worktree == r.defaultBranch {
		return fmt.Errorf("gitrepo: cannot rename in default branch; create a draft first")
	}
	_, err := r.commitLocked(CommitRequest{
		Worktree: worktree, Message: "Rename " + oldPath + " to " + newPath,
		AuthorName: authorName, AuthorEmail: authorEmail,
		Ops: []CommitOp{{Op: OpRename, From: oldPath, To: newPath}},
	}, true)
	return err
}

// Read returns the bytes of path within the given worktree. Empty
// worktree reads the main checkout. Path traversal outside the
// worktree is rejected.
func (r *Repo) Read(worktree, path string) ([]byte, error) {
	return r.ReadUpTo(worktree, path, math.MaxInt64)
}

// ErrTooLarge is a file that is over the caller's limit.
var ErrTooLarge = errors.New("the file is too large")

// ReadUpTo is Read for a caller with a limit: a file of more than limit bytes is
// ErrTooLarge, and none of it is read.
func (r *Repo) ReadUpTo(worktree, path string, limit int64) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir, err := r.checkWorktree(worktree)
	if err != nil {
		return nil, err
	}
	var content []byte
	full, err := readPath(dir, path)
	if err == nil {
		if fi, serr := os.Stat(full); serr == nil && fi.Size() > limit {
			return nil, fmt.Errorf("gitrepo: %s: %w: %d bytes, and %d are allowed", path, ErrTooLarge, fi.Size(), limit)
		}
		content, err = os.ReadFile(full)
	}
	if pe := (*os.PathError)(nil); errors.As(err, &pe) {
		// Callers hand the error on to people: it names the file as they did,
		// not where the server keeps it.
		return nil, &os.PathError{Op: "open", Path: path, Err: pe.Err}
	}
	return content, err
}

// Write puts content at path and commits and pushes it, through Commit's
// shared path (one write op, no base). An empty worktree (or the default
// branch's name) starts a new draft named by Commit's rules
// (<user>-<message slug>, then -2, -3 when taken) and returns its id; a
// worktree id commits to that draft.
//
// The commit is authored as the requesting user. An empty message is
// rejected: a new draft's id derives from it.
//
// **Ensures:** Version is the written file's new version.
// **On error:** Commit's errors; nothing was saved.
func (r *Repo) Write(worktree, path string, content []byte, authorName, authorEmail, message string) (WriteResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	res, err := r.commitLocked(CommitRequest{
		Worktree: worktree, Message: message,
		AuthorName: authorName, AuthorEmail: authorEmail,
		Ops: []CommitOp{{Op: OpWrite, Path: path, Content: content}},
	}, false)
	if err != nil {
		return WriteResult{}, err
	}
	out := WriteResult{Worktree: res.Worktree, Commit: res.Commit}
	for _, v := range res.Versions { // exactly one path
		out.Version = v
	}
	return out, nil
}

// CreateWorktree adds a new draft worktree branched off `from` (default
// branch when empty) with the given id.
func (r *Repo) CreateWorktree(from, id string) (Worktree, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if id == "" {
		return Worktree{}, fmt.Errorf("gitrepo: worktree id is required")
	}
	if !plainDraftID(id) {
		return Worktree{}, fmt.Errorf("gitrepo: %q is not a name for a worktree", id)
	}
	return r.createWorktreeLocked(from, id)
}

// createWorktreeLocked is the lock-held worktree creator behind
// git.worktrees.create. It reuses an existing directory if one is already
// checked out for this id; drafts Commit creates never reuse an id.
func (r *Repo) createWorktreeLocked(from, id string) (Worktree, error) {
	if from == "" {
		from = r.defaultBranch
	}
	branch := r.draftPrefix + "/" + id
	dir := filepath.Join(r.worktreeRoot, id)
	if _, err := os.Stat(dir); err == nil {
		return Worktree{ID: id, Branch: branch, Path: dir}, nil
	}
	if _, err := run(r.mainDir, "worktree", "add", "-b", branch, dir, from); err != nil {
		return Worktree{}, fmt.Errorf("gitrepo: worktree add: %w", err)
	}
	return Worktree{ID: id, Branch: branch, Path: dir}, nil
}

// Worktrees lists the draft worktrees (the main checkout and any
// non-draft branches are excluded).
func (r *Repo) Worktrees() ([]Worktree, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.worktreesLocked()
}

// worktreesLocked is Worktrees with r.mu held, sorted by id.
func (r *Repo) worktreesLocked() ([]Worktree, error) {
	out, err := run(r.mainDir, "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	var res []Worktree
	for _, block := range strings.Split(strings.TrimSpace(out), "\n\n") {
		var path, branch string
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "worktree "):
				path = strings.TrimPrefix(line, "worktree ")
			case strings.HasPrefix(line, "branch "):
				branch = strings.TrimPrefix(strings.TrimPrefix(line, "branch "), "refs/heads/")
			}
		}
		if branch == "" || !strings.HasPrefix(branch, r.draftPrefix+"/") {
			continue
		}
		res = append(res, Worktree{
			ID:     strings.TrimPrefix(branch, r.draftPrefix+"/"),
			Branch: branch,
			Path:   path,
		})
	}
	sort.Slice(res, func(i, j int) bool { return res[i].ID < res[j].ID })
	return res, nil
}

// Merge merges a draft worktree's branch into the default branch and
// pushes: the original publish, kept for git.worktrees.merge. It is
// publishLocked with no expect_head, no expect_trunk and git's default
// message, so it keeps every guarantee documented there.
//
// **Ensures:** a conflict is data (Conflict true, Files the conflicted
// paths, main clean); a push failure is an error, main is reset to origin
// and the draft is kept; deleteAfter removes the draft and its details
// branch only after the push succeeded.
// **On error:** an unknown draft, a failed fetch, a merge failing for a
// reason other than content conflicts, or a push failure.
func (r *Repo) Merge(id string, deleteAfter bool, authorName, authorEmail string) (MergeResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	res, err := r.publishLocked(PublishRequest{
		Worktree: id, DeleteAfter: deleteAfter,
		AuthorName: authorName, AuthorEmail: authorEmail,
	})
	if err != nil {
		return MergeResult{}, err
	}
	switch res.Status {
	case PublishConflict:
		files := make([]string, 0, len(res.Files))
		for _, f := range res.Files {
			files = append(files, f.Path)
		}
		return MergeResult{Conflict: true, Files: files}, nil
	case PublishPublished:
		return MergeResult{Merged: true, Commit: res.Commit}, nil
	}
	return MergeResult{}, fmt.Errorf("gitrepo: merge %q: unexpected status %q", id, res.Status)
}

// syncMainLocked fetches origin and fast-forwards the main checkout to
// origin's default branch; if it cannot fast-forward it resets the checkout
// to origin's branch (see publishLocked's invariant). The caller holds r.mu.
func (r *Repo) syncMainLocked() error {
	if err := fetch(r.mainDir, "origin"); err != nil {
		return fmt.Errorf("gitrepo: fetch: %w", err)
	}
	if _, err := run(r.mainDir, "merge", "--ff-only", "origin/"+r.defaultBranch); err != nil {
		if _, rerr := run(r.mainDir, "reset", "--hard", "origin/"+r.defaultBranch); rerr != nil {
			return fmt.Errorf("gitrepo: reset main to origin: %w", rerr)
		}
	}
	return r.dropUnlandedLocked()
}

// dropUnlandedLocked takes a merge that origin does not have out of the main checkout: a
// program that ended between a publish's merge and its push leaves one, and the next publish
// would take it along. See publishLocked's invariant for why nothing is lost. The caller
// holds r.mu and has fetched origin.
func (r *Repo) dropUnlandedLocked() error {
	trunk := "refs/remotes/origin/" + r.defaultBranch
	if r.isAncestorLocked("HEAD", trunk) {
		return nil
	}
	if _, err := run(r.mainDir, "reset", "-q", "--hard", trunk); err != nil {
		return fmt.Errorf("gitrepo: reset main to origin: %w", err)
	}
	return nil
}

// --- helpers ---

// safeJoin joins dir and a client-supplied relative path, refusing any
// result that escapes dir (path traversal). The path is cleaned and
// must stay under dir.
func safeJoin(dir, rel string) (string, error) {
	clean := filepath.Clean("/" + rel) // force-rooted clean drops ../ at the top
	full := filepath.Join(dir, clean)
	rootAbs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	fullAbs, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	if fullAbs != rootAbs && !strings.HasPrefix(fullAbs, rootAbs+string(filepath.Separator)) {
		return "", fmt.Errorf("gitrepo: path %q escapes the worktree", rel)
	}
	return full, nil
}

// readPath is where the file or folder rel of the worktree at dir is read. A symbolic
// link is followed within the worktree's own files.
//
// **On error:** rel is not there (fs.ErrNotExist), or is not one of the worktree's files.
func readPath(dir, rel string) (string, error) {
	full, err := safeJoin(dir, rel)
	if err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", err
	}
	in, err := filepath.Rel(root, real)
	if err != nil {
		return "", err
	}
	first, _, _ := strings.Cut(filepath.ToSlash(in), "/")
	if first == ".." || strings.EqualFold(first, ".git") {
		return "", fmt.Errorf("gitrepo: %q is not a file of the worktree", rel)
	}
	return real, nil
}

func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return sortedStrings(out)
}
