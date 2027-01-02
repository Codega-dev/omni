package gitrepo

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sort"
	"strings"
)

// Publish statuses. They are answers, not errors, so a client can act on them.
const (
	// PublishPublished: the draft was merged into trunk and the push landed.
	PublishPublished = "published"
	// PublishMoved: the draft's head is not the commit the caller validated.
	PublishMoved = "moved"
	// PublishTrunkMoved: origin's trunk is not the commit the caller validated against.
	PublishTrunkMoved = "trunk_moved"
	// PublishConflict: the merge conflicts; nothing was merged.
	PublishConflict = "conflict"
)

// PublishRequest is the input to Publish.
type PublishRequest struct {
	Worktree string
	// ExpectHead is the draft commit the caller validated (required by Publish).
	ExpectHead string
	// ExpectTrunk, when set, is the trunk commit the caller validated against.
	ExpectTrunk string
	// Message is the merge commit message; empty means "Merge <branch>".
	Message string
	// DeleteAfter removes the draft and its details after a landed push.
	DeleteAfter bool
	AuthorName  string
	AuthorEmail string
}

// ConflictFile is one conflicted path with the three versions a client needs
// to merge it without another round trip. A version is "" when that side has
// no such file (added on one side, or deleted). Each non-empty version reads
// back through ReadVersion.
type ConflictFile struct {
	Path         string `json:"path"`
	BaseVersion  string `json:"base_version"`
	DraftVersion string `json:"draft_version"`
	TrunkVersion string `json:"trunk_version"`
}

// PublishResult is the answer to Publish.
type PublishResult struct {
	Status string `json:"status"`
	// Commit is the merge commit (published).
	Commit string `json:"commit,omitempty"`
	// TrunkBefore and TrunkAfter are trunk's commits around a landed publish.
	TrunkBefore string `json:"trunk_before,omitempty"`
	TrunkAfter  string `json:"trunk_after,omitempty"`
	// Head is the draft's head now (moved).
	Head string `json:"head,omitempty"`
	// Trunk is origin's trunk now (trunk_moved, conflict).
	Trunk string `json:"trunk,omitempty"`
	// Files are the conflicted paths (conflict), sorted by path.
	Files []ConflictFile `json:"files,omitempty"`
}

// Publish merges a draft into trunk only if the draft is still the commit the
// caller validated, and pushes. It does not rebase: a merge keeps the draft's
// history and pushed branch intact.
//
// **Requires:** Worktree names a draft; ExpectHead is set.
// **Ensures:**
//   - ExpectHead is checked first, under the repo lock, before any fetch or
//     checkout: a different head answers "moved" with nothing done.
//   - ExpectTrunk is checked after the fetch against origin's trunk: a
//     different one answers "trunk_moved" with nothing done.
//   - A conflict answers "conflict" with three versions per file, the merge
//     aborted and main clean; the draft is kept.
//   - "published" only after the push landed, also when origin has it although the
//     push failed, as one that was stopped may; DeleteAfter then removes the
//     draft, its worktree, its details branch and both origin branches.
//
// **On error:** an unknown draft, a failed fetch, a merge failing for a reason
// other than content conflicts, or a push failure (main is reset to origin,
// the draft and its details are kept; nothing landed, or the error says that origin could
// not be asked or may still take it).
func (r *Repo) Publish(req PublishRequest) (PublishResult, error) {
	if req.ExpectHead == "" {
		return PublishResult{}, fmt.Errorf("gitrepo: publish needs expect_head")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.publishLocked(req)
}

// publishLocked is the one merge-and-push path behind Publish and Merge.
//
// **invariant:** the main checkout never holds work origin lacks. Nothing
// else commits to it (Write, Remove and Rename refuse the default branch;
// Pull only fast-forwards), so resetting it to origin loses nothing.
//
// The details branch is never merged: trunk gets only the draft's own branch.
// The caller holds r.mu.
func (r *Repo) publishLocked(req PublishRequest) (PublishResult, error) {
	id := req.Worktree
	branch := r.draftPrefix + "/" + id
	head, err := run(r.mainDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return PublishResult{}, fmt.Errorf("gitrepo: unknown draft %q", id)
	}
	head = strings.TrimSpace(head)
	if req.ExpectHead != "" && req.ExpectHead != head {
		return PublishResult{Status: PublishMoved, Head: head}, nil
	}
	if err := r.endMergeLocked(); err != nil {
		return PublishResult{}, err
	}
	if _, err := run(r.mainDir, "checkout", r.defaultBranch); err != nil {
		return PublishResult{}, err
	}
	if err := r.syncMainLocked(); err != nil {
		return PublishResult{}, err
	}
	trunk, err := run(r.mainDir, "rev-parse", "HEAD")
	if err != nil {
		return PublishResult{}, err
	}
	trunk = strings.TrimSpace(trunk)
	if req.ExpectTrunk != "" && req.ExpectTrunk != trunk {
		return PublishResult{Status: PublishTrunkMoved, Trunk: trunk}, nil
	}
	msg := req.Message
	if msg == "" {
		msg = "Merge " + branch
	}
	if _, err := run(r.mainDir, "update-ref", publishingRef, trunk); err != nil {
		return PublishResult{}, err
	}
	defer func() {
		if err := r.settleLocked(); err != nil {
			log.Printf("git plugin: %v", err)
		}
	}()
	if _, err := runAuthored(r.mainDir, req.AuthorName, req.AuthorEmail,
		"merge", "--no-ff", "-m", msg, branch); err != nil {
		files := r.conflictFilesLocked()
		if rerr := r.endMergeLocked(); rerr != nil {
			return PublishResult{}, rerr
		}
		if len(files) > 0 {
			return PublishResult{Status: PublishConflict, Trunk: trunk, Files: files}, nil
		}
		// Not a content conflict (e.g. unrelated histories): report git's own
		// message rather than a conflict with no files.
		_, _ = run(r.mainDir, "reset", "--hard", "origin/"+r.defaultBranch)
		return PublishResult{}, fmt.Errorf("gitrepo: merge %s: %w", branch, err)
	}
	sha, _ := run(r.mainDir, "rev-parse", "HEAD")
	sha = strings.TrimSpace(sha)
	if _, err := run(r.mainDir, "push", "origin", r.defaultBranch); err != nil {
		// Undo the local merge so main matches origin again. Refresh the
		// remote-tracking ref first (best effort): the push may have lost a race.
		ferr := fetch(r.mainDir, "origin")
		if r.isAncestorLocked(sha, "refs/remotes/origin/"+r.defaultBranch) {
			return r.publishedLocked(req, trunk, sha), nil // it landed, and only the answer did not come
		}
		if _, rerr := run(r.mainDir, "reset", "--hard", "origin/"+r.defaultBranch); rerr != nil {
			return PublishResult{}, fmt.Errorf("gitrepo: publish did not land: push %s: %v; reset main failed: %w", r.defaultBranch, err, rerr)
		}
		if ferr != nil {
			return PublishResult{}, fmt.Errorf("gitrepo: origin did not say whether the publish landed (draft %q kept; the next pull shows it): push %s: %w", id, r.defaultBranch, err)
		}
		if errors.Is(err, errTooLong) { // origin may still be at it, in a hook for instance
			return PublishResult{}, fmt.Errorf("gitrepo: the publish had not landed when origin was asked (draft %q kept; the next pull shows it if it still does): push %s: %w", id, r.defaultBranch, err)
		}
		return PublishResult{}, fmt.Errorf("gitrepo: publish did not land (draft %q kept, main reset to origin): push %s: %w", id, r.defaultBranch, err)
	}
	return r.publishedLocked(req, trunk, sha), nil
}

// publishedLocked is publishLocked's end once origin has the merge commit sha.
func (r *Repo) publishedLocked(req PublishRequest, trunk, sha string) PublishResult {
	_, _ = run(r.mainDir, "update-ref", "-d", publishingRef)
	if req.DeleteAfter {
		id, branch := req.Worktree, r.draftPrefix+"/"+req.Worktree
		_, _ = run(r.mainDir, "worktree", "remove", "--force", filepath.Join(r.worktreeRoot, id))
		_, _ = run(r.mainDir, "branch", "-D", branch)
		_, _ = run(r.mainDir, "push", "origin", "--delete", branch)
		// The draft is published: its details (comments, assignee) go with it.
		r.dropMetaLocked(id, true)
	}
	return PublishResult{Status: PublishPublished, Commit: sha, TrunkBefore: trunk, TrunkAfter: sha}
}

// publishingRef is there while a publish has a merge in the main checkout that origin may
// not have, and is the commit that the checkout was at before.
const publishingRef = "refs/publishing/from"

// settleLocked ends a publish that was cut off, by the end of the program for instance: the
// main checkout goes back to where it was before the merge, unless origin has the merge.
// Without such a publish it changes nothing, so a checkout that is not origin's for another
// reason, a rewritten history, is left as it is. It does not ask origin: if the merge landed
// unheard, the next pull brings it. The caller holds r.mu.
func (r *Repo) settleLocked() error {
	from, err := r.refShaLocked(publishingRef)
	if err != nil || from == "" {
		return err
	}
	to := from
	if r.isAncestorLocked("HEAD", "refs/remotes/origin/"+r.defaultBranch) {
		to = "HEAD"
	}
	if _, err := run(r.mainDir, "reset", "-q", "--hard", to); err != nil {
		return fmt.Errorf("gitrepo: undo a publish that was cut off: %w", err)
	}
	_, err = run(r.mainDir, "update-ref", "-d", publishingRef)
	return err
}

// endMergeLocked puts the main checkout back at its HEAD when a merge is
// unfinished there, from this call or from one that could not clean up. It
// resets rather than asking git to abort: "merge --abort" refuses when a
// conflicted file is also a folder of the other side, and with the merge left
// in place every later publish fails. Untracked files stay. The caller holds
// r.mu; see publishLocked's invariant for why a reset loses nothing.
func (r *Repo) endMergeLocked() error {
	_, merging := run(r.mainDir, "rev-parse", "-q", "--verify", "MERGE_HEAD")
	if merging != nil && len(r.conflictFilesLocked()) == 0 {
		return nil
	}
	if _, err := run(r.mainDir, "reset", "-q", "--hard", "HEAD"); err != nil {
		return fmt.Errorf("gitrepo: end the unfinished merge: %w", err)
	}
	return nil
}

// conflictFilesLocked reads the unmerged index of a merge in progress in the
// main checkout: for each path, stage 1 is the merge base, stage 2 trunk and
// stage 3 the draft. Sorted by path; empty when nothing is unmerged.
func (r *Repo) conflictFilesLocked() []ConflictFile {
	return unmergedFiles(r.mainDir, false)
}

// unmergedFiles reads the unmerged index of the merge in progress in dir.
// Stage 1 is the merge base; stage 2 is "ours" and stage 3 "theirs", which
// are the draft and trunk when draftIsOurs (a trunk folded into a draft) and
// trunk and the draft otherwise (a draft merged into trunk). Sorted by path.
func unmergedFiles(dir string, draftIsOurs bool) []ConflictFile {
	out, err := run(dir, "ls-files", "-u", "-z")
	if err != nil {
		return nil
	}
	byPath := map[string]*ConflictFile{}
	for _, rec := range strings.Split(out, "\x00") {
		// "<mode> SP <object> SP <stage> TAB <path>"
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		if len(f) != 3 {
			continue
		}
		c := byPath[path]
		if c == nil {
			c = &ConflictFile{Path: path}
			byPath[path] = c
		}
		switch f[2] {
		case "1":
			c.BaseVersion = f[1]
		case "2":
			if draftIsOurs {
				c.DraftVersion = f[1]
			} else {
				c.TrunkVersion = f[1]
			}
		case "3":
			if draftIsOurs {
				c.TrunkVersion = f[1]
			} else {
				c.DraftVersion = f[1]
			}
		}
	}
	files := make([]ConflictFile, 0, len(byPath))
	for _, c := range byPath {
		files = append(files, *c)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files
}
