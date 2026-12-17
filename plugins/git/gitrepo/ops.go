package gitrepo

import (
	"fmt"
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
	dir := r.dirFor(worktree)
	if worktree != "" && worktree != r.defaultBranch {
		if _, err := os.Stat(dir); err != nil {
			return nil, fmt.Errorf("gitrepo: unknown worktree %q", worktree)
		}
	}
	target := dir
	if path != "" && path != "/" {
		var err error
		target, err = safeJoin(dir, path)
		if err != nil {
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
	r.mu.Lock()
	defer r.mu.Unlock()
	dir := r.dirFor(worktree)
	if worktree != "" && worktree != r.defaultBranch {
		if _, err := os.Stat(dir); err != nil {
			return nil, fmt.Errorf("gitrepo: unknown worktree %q", worktree)
		}
	}
	full, err := safeJoin(dir, path)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(full)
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

// DeleteWorktree removes a draft worktree, its local branch, its details
// branch, and (best effort) both origin branches.
func (r *Repo) DeleteWorktree(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir := filepath.Join(r.worktreeRoot, id)
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("gitrepo: unknown worktree %q", id)
	}
	branch := r.draftPrefix + "/" + id
	if _, err := run(r.mainDir, "worktree", "remove", "--force", dir); err != nil {
		return fmt.Errorf("gitrepo: worktree remove: %w", err)
	}
	_, _ = run(r.mainDir, "branch", "-D", branch)
	_, _ = run(r.mainDir, "push", "origin", "--delete", branch)
	r.dropMetaLocked(id, true)
	return nil
}

// Merge merges a draft worktree's branch into the default branch and
// pushes. It first fetches origin and brings the main checkout level with
// origin's default branch, so the merge is against current origin.
//
// **invariant:** the main checkout never holds work origin lacks. Nothing
// else commits to it (Write, Remove and Rename refuse the default branch;
// Pull only fast-forwards), so resetting it to origin loses nothing.
//
// Outcomes:
//   - Conflict: the merge is aborted (main stays clean) and the result has
//     Conflict true and the conflicted Files; the error is nil.
//   - Push failure after a clean local merge: main is reset to origin's
//     default branch, so it never stays diverged, and an error says the
//     publish did not land. The draft branch and worktree are kept.
//   - Any other git failure (e.g. unknown draft): an error; the draft is kept.
//
// deleteAfter removes the draft and its details branch (locally and on
// origin) only after the push succeeded; a conflict, a failed push or any
// other error keeps both. The details branch is never merged: trunk gets
// only the draft's own branch.
func (r *Repo) Merge(id string, deleteAfter bool, authorName, authorEmail string) (MergeResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	branch := r.draftPrefix + "/" + id
	if _, err := run(r.mainDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch); err != nil {
		return MergeResult{}, fmt.Errorf("gitrepo: unknown draft %q", id)
	}
	if _, err := run(r.mainDir, "checkout", r.defaultBranch); err != nil {
		return MergeResult{}, err
	}
	if err := r.syncMainLocked(); err != nil {
		return MergeResult{}, err
	}
	if _, err := runAuthored(r.mainDir, authorName, authorEmail,
		"merge", "--no-ff", "-m", "Merge "+branch, branch); err != nil {
		files, _ := run(r.mainDir, "diff", "--name-only", "--diff-filter=U")
		_, _ = run(r.mainDir, "merge", "--abort")
		if conflicted := splitLines(files); len(conflicted) > 0 {
			return MergeResult{Conflict: true, Files: conflicted}, nil
		}
		// Not a content conflict (e.g. unrelated histories): report git's own
		// message rather than a conflict with no files.
		_, _ = run(r.mainDir, "reset", "--hard", "origin/"+r.defaultBranch)
		return MergeResult{}, fmt.Errorf("gitrepo: merge %s: %w", branch, err)
	}
	sha, _ := run(r.mainDir, "rev-parse", "HEAD")
	res := MergeResult{Merged: true, Commit: strings.TrimSpace(sha)}
	if _, err := run(r.mainDir, "push", "origin", r.defaultBranch); err != nil {
		// Undo the local merge so main matches origin again. Refresh the
		// remote-tracking ref first (best effort): the push may have lost a race.
		_, _ = run(r.mainDir, "fetch", "origin")
		if _, rerr := run(r.mainDir, "reset", "--hard", "origin/"+r.defaultBranch); rerr != nil {
			return MergeResult{}, fmt.Errorf("gitrepo: publish did not land: push %s: %v; reset main failed: %w", r.defaultBranch, err, rerr)
		}
		return MergeResult{}, fmt.Errorf("gitrepo: publish did not land (draft %q kept, main reset to origin): push %s: %w", id, r.defaultBranch, err)
	}
	if deleteAfter {
		_, _ = run(r.mainDir, "worktree", "remove", "--force", filepath.Join(r.worktreeRoot, id))
		_, _ = run(r.mainDir, "branch", "-D", branch)
		_, _ = run(r.mainDir, "push", "origin", "--delete", branch)
		// The draft is published: its details (comments, assignee) go with it.
		r.dropMetaLocked(id, true)
	}
	return res, nil
}

// syncMainLocked fetches origin and fast-forwards the main checkout to
// origin's default branch; if it cannot fast-forward it resets the checkout
// to origin's branch (see Merge's invariant). The caller holds r.mu.
func (r *Repo) syncMainLocked() error {
	if _, err := run(r.mainDir, "fetch", "origin"); err != nil {
		return fmt.Errorf("gitrepo: fetch: %w", err)
	}
	if _, err := run(r.mainDir, "merge", "--ff-only", "origin/"+r.defaultBranch); err != nil {
		if _, rerr := run(r.mainDir, "reset", "--hard", "origin/"+r.defaultBranch); rerr != nil {
			return fmt.Errorf("gitrepo: reset main to origin: %w", rerr)
		}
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

func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return sortedStrings(out)
}
