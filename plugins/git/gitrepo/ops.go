package gitrepo

import (
	"fmt"
	"os"
	"path/filepath"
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

// Remove deletes path (file or directory tree) from a draft worktree and
// commits. Removing from the default branch is not allowed — create a draft
// first.
func (r *Repo) Remove(worktree, path, authorName, authorEmail string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if worktree == "" || worktree == r.defaultBranch {
		return fmt.Errorf("gitrepo: cannot remove from default branch; create a draft first")
	}
	dir := filepath.Join(r.worktreeRoot, worktree)
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("gitrepo: unknown worktree %q", worktree)
	}
	if _, err := safeJoin(dir, path); err != nil {
		return err
	}
	if _, err := run(dir, "rm", "-r", "-f", "--", path); err != nil {
		return err
	}
	_, err := runAuthored(dir, authorName, authorEmail, "commit", "-m", "Remove "+path)
	return err
}

// Rename moves oldPath to newPath within a draft worktree using git mv and
// commits. Renaming in the default branch is not allowed.
func (r *Repo) Rename(worktree, oldPath, newPath, authorName, authorEmail string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if worktree == "" || worktree == r.defaultBranch {
		return fmt.Errorf("gitrepo: cannot rename in default branch; create a draft first")
	}
	dir := filepath.Join(r.worktreeRoot, worktree)
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("gitrepo: unknown worktree %q", worktree)
	}
	if _, err := safeJoin(dir, oldPath); err != nil {
		return err
	}
	if _, err := safeJoin(dir, newPath); err != nil {
		return err
	}
	if _, err := run(dir, "mv", oldPath, newPath); err != nil {
		return err
	}
	_, err := runAuthored(dir, authorName, authorEmail, "commit", "-m",
		"Rename "+oldPath+" to "+newPath)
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

// Write applies content to path and commits it. Empty worktree means
// "main" — which is never committed to directly, so Write first
// creates a new draft worktree (branch off main), returning its id.
// Writing to an existing worktree commits there. Either way the draft
// branch is pushed to origin so the work survives a plugin restart.
//
// The commit is authored as the requesting user. An empty message is
// rejected — the worktree id derives from it.
func (r *Repo) Write(worktree, path string, content []byte, authorName, authorEmail, message string) (WriteResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if strings.TrimSpace(message) == "" {
		return WriteResult{}, fmt.Errorf("gitrepo: commit message is required")
	}

	if worktree == "" || worktree == r.defaultBranch {
		id := worktreeID(authorName, authorEmail, message)
		wt, err := r.createWorktreeLocked(r.defaultBranch, id)
		if err != nil {
			return WriteResult{}, err
		}
		worktree = wt.ID
	}

	dir := filepath.Join(r.worktreeRoot, worktree)
	if _, err := os.Stat(dir); err != nil {
		return WriteResult{}, fmt.Errorf("gitrepo: unknown worktree %q", worktree)
	}
	full, err := safeJoin(dir, path)
	if err != nil {
		return WriteResult{}, err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return WriteResult{}, fmt.Errorf("gitrepo: mkdir: %w", err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		return WriteResult{}, fmt.Errorf("gitrepo: write file: %w", err)
	}
	if _, err := run(dir, "add", "--", path); err != nil {
		return WriteResult{}, err
	}
	if _, err := runAuthored(dir, authorName, authorEmail, "commit", "-m", message); err != nil {
		return WriteResult{}, err
	}
	sha, _ := run(dir, "rev-parse", "HEAD")
	branch := r.draftPrefix + "/" + worktree
	res := WriteResult{Worktree: worktree, Commit: strings.TrimSpace(sha)}
	if _, err := run(dir, "push", "-u", "origin", branch); err != nil {
		return res, fmt.Errorf("gitrepo: push draft branch: %w", err)
	}
	return res, nil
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

// createWorktreeLocked is the lock-held worktree creator. Reuses an
// existing directory if one is already checked out for this id.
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
	return res, nil
}

// DeleteWorktree removes a draft worktree, its local branch, and (best
// effort) its origin branch.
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
// deleteAfter removes the draft only after the push succeeded.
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

// worktreeID builds the deterministic worktree id:
// <username>-<first 15 slug chars of the commit message>. Username is
// the email local-part, falling back to the author name, then "anon".
func worktreeID(name, email, message string) string {
	user := ""
	if at := strings.IndexByte(email, '@'); at > 0 {
		user = email[:at]
	}
	if user == "" {
		user = name
	}
	if user == "" {
		user = "anon"
	}
	return slug(user) + "-" + truncate(slug(message), 15)
}

// slug lowercases and reduces a string to [a-z0-9-], collapsing runs
// and trimming dashes.
func slug(s string) string {
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.Trim(s[:n], "-")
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
