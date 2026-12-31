package gitrepo

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Restore brings the local drafts and details branches level with origin:
// every draft branch and details branch on origin gets a local counterpart,
// and every draft gets a worktree. It is idempotent, so Open runs it on every
// start and a caller may run it again.
//
// **invariant:** Restore never resets a branch that is ahead of origin: it
// pushes it. A branch that has diverged from origin, or whose origin branch
// is gone, is kept as it is and logged.
//
// **Requires:** nothing beyond an open Repo.
// **Ensures:** each origin draft has a worktree at <worktrees>/<id> on a
// local branch at least as new as origin's; each origin details branch has a
// local branch likewise (a details branch gets no worktree).
// **On error:** fetching origin failed (nothing changed), or the joined
// failures of individual drafts, each of which was skipped.
func (r *Repo) Restore() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.restoreLocked()
}

// restoreLocked is Restore with r.mu held.
func (r *Repo) restoreLocked() error {
	p, mp := r.draftPrefix, r.draftPrefix+"-meta"
	if err := fetch(r.mainDir, "-q", "--prune", "origin",
		"+refs/heads/"+p+"/*:refs/remotes/origin/"+p+"/*",
		"+refs/heads/"+mp+"/*:refs/remotes/origin/"+mp+"/*"); err != nil {
		return fmt.Errorf("gitrepo: restore: fetch drafts: %w", err)
	}
	var errs []error

	remoteDrafts, err := r.remoteRefsLocked(p)
	if err != nil {
		return err
	}
	for id, sha := range remoteDrafts {
		if err := r.restoreDraftLocked(id, sha); err != nil {
			errs = append(errs, fmt.Errorf("draft %s: %w", id, err))
		}
	}
	remoteMeta, err := r.remoteRefsLocked(mp)
	if err != nil {
		return err
	}
	for id, sha := range remoteMeta {
		if err := r.restoreMetaLocked(id, sha); err != nil {
			errs = append(errs, fmt.Errorf("details %s: %w", id, err))
		}
	}

	// Local branches origin no longer has are kept, never deleted.
	if wts, err := r.worktreesLocked(); err == nil {
		for _, wt := range wts {
			if _, ok := remoteDrafts[wt.ID]; !ok {
				log.Printf("git plugin: restore: draft %s is not on origin; kept", wt.ID)
			}
		}
	}
	if locals, err := r.localRefsLocked(mp); err == nil {
		for id := range locals {
			if _, ok := remoteMeta[id]; !ok {
				log.Printf("git plugin: restore: details of %s are not on origin; kept", id)
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("gitrepo: restore: %w", errors.Join(errs...))
	}
	return nil
}

// remoteRefsLocked maps id -> commit for the remote-tracking branches under
// origin/<prefix>/. Names with a slash after the prefix are not drafts and
// are skipped.
func (r *Repo) remoteRefsLocked(prefix string) (map[string]string, error) {
	return r.refsUnderLocked("refs/remotes/origin/" + prefix + "/")
}

// localRefsLocked is remoteRefsLocked for local branches.
func (r *Repo) localRefsLocked(prefix string) (map[string]string, error) {
	return r.refsUnderLocked("refs/heads/" + prefix + "/")
}

func (r *Repo) refsUnderLocked(under string) (map[string]string, error) {
	out, err := run(r.mainDir, "for-each-ref", "--format=%(objectname) %(refname)", under)
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for _, line := range splitLines(out) {
		sha, name, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		id := strings.TrimPrefix(name, under)
		if id == "" || strings.Contains(id, "/") {
			log.Printf("git plugin: restore: ignoring %s", name)
			continue
		}
		refs[id] = sha
	}
	return refs, nil
}

// isAncestorLocked reports whether commit a is an ancestor of (or equal to) b.
func (r *Repo) isAncestorLocked(a, b string) bool {
	_, err := run(r.mainDir, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

// restoreDraftLocked makes draft id's local branch and worktree match
// origin's commit remote, or push it when the local branch is ahead.
func (r *Repo) restoreDraftLocked(id, remote string) error {
	branch := r.draftPrefix + "/" + id
	dir := filepath.Join(r.worktreeRoot, id)
	local, err := r.refShaLocked("refs/heads/" + branch)
	if err != nil {
		return err
	}
	_, statErr := os.Stat(dir)
	hasDir := statErr == nil
	switch {
	case local == "" && hasDir:
		return fmt.Errorf("%s exists but is not on branch %s; left alone", dir, branch)
	case local == "":
		if _, err := run(r.mainDir, "worktree", "add", "-q", "--track", "-b", branch, dir, "refs/remotes/origin/"+branch); err != nil {
			_, _ = run(r.mainDir, "worktree", "prune")
			return fmt.Errorf("worktree add: %w", err)
		}
		return nil
	case !hasDir:
		_, _ = run(r.mainDir, "worktree", "prune")
		if _, err := run(r.mainDir, "worktree", "add", "-q", dir, branch); err != nil {
			return fmt.Errorf("worktree add: %w", err)
		}
		_, _ = run(dir, "branch", "--set-upstream-to=origin/"+branch)
	}
	switch {
	case local == remote:
		return nil
	case r.isAncestorLocked(local, remote):
		if err := restoreCleanLocked(dir); err != nil {
			return err
		}
		_, err := run(dir, "merge", "-q", "--ff-only", remote)
		return err
	case r.isAncestorLocked(remote, local):
		_, err := run(dir, "push", "-q", "-u", "origin", branch)
		return err
	}
	log.Printf("git plugin: restore: draft %s has diverged from origin; kept as it is", id)
	return nil
}

// restoreMetaLocked makes draft id's local details branch match origin's
// commit remote, or push it when the local branch is ahead.
func (r *Repo) restoreMetaLocked(id, remote string) error {
	ref := "refs/heads/" + r.metaBranch(id)
	local, err := r.refShaLocked(ref)
	if err != nil {
		return err
	}
	switch {
	case local == remote:
		return nil
	case local == "":
		_, err := run(r.mainDir, "update-ref", ref, remote, strings.Repeat("0", len(remote)))
		return err
	case r.isAncestorLocked(local, remote):
		_, err := run(r.mainDir, "update-ref", ref, remote, local)
		return err
	case r.isAncestorLocked(remote, local):
		_, err := run(r.mainDir, "push", "-q", "origin", ref+":"+ref)
		return err
	}
	log.Printf("git plugin: restore: details of %s have diverged from origin; kept as they are", id)
	return nil
}

// DraftInfo describes one draft for git.drafts.list.
type DraftInfo struct {
	ID     string `json:"id"`
	Branch string `json:"branch"`
	// Head is the draft's HEAD commit; Updated its committer date (RFC 3339).
	Head    string `json:"head"`
	Updated string `json:"updated"`
	// Ahead counts the draft's commits that trunk lacks.
	Ahead int `json:"ahead"`
	// Pushed is false while the local branch differs from origin's.
	Pushed bool `json:"pushed"`
	// MetaVersion is the details branch's commit, "" when there is none.
	MetaVersion string `json:"meta_version"`
	// Details is the draft's draft.json when it exists and is valid JSON.
	Details json.RawMessage `json:"details,omitempty"`
}

// Drafts lists every draft worktree with its details, sorted by id.
//
// **Ensures:** Pushed compares against the last-fetched origin branch, so it
// is accurate after every push and after Restore.
// **On error:** a git failure; no partial list.
func (r *Repo) Drafts() ([]DraftInfo, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	wts, err := r.worktreesLocked()
	if err != nil {
		return nil, err
	}
	refs, err := r.draftRefsLocked()
	if err != nil {
		return nil, err
	}
	trunk := refs["refs/heads/"+r.defaultBranch].commit
	out := make([]DraftInfo, 0, len(wts))
	for _, wt := range wts {
		at, ok := refs["refs/heads/"+wt.Branch]
		if !ok {
			return nil, fmt.Errorf("gitrepo: draft %s has no branch %s", wt.ID, wt.Branch)
		}
		info := DraftInfo{ID: wt.ID, Branch: wt.Branch, Head: at.commit, Updated: at.date,
			Pushed:      refs["refs/remotes/origin/"+wt.Branch].commit == at.commit,
			MetaVersion: refs["refs/heads/"+r.metaBranch(wt.ID)].commit}
		if info.Ahead, err = r.ahead.get(wt.ID, at.commit+" "+trunk, func() (int, error) {
			n, err := run(r.mainDir, "rev-list", "--count", trunk+".."+at.commit)
			if err != nil {
				return 0, err
			}
			return strconv.Atoi(strings.TrimSpace(n))
		}); err != nil {
			return nil, err
		}
		if info.MetaVersion != "" {
			// A draft without the file has none; a failure is asked about again.
			info.Details, _ = r.details.get(wt.ID, info.MetaVersion, func() (json.RawMessage, error) {
				raw, err := run(r.mainDir, "cat-file", "blob", info.MetaVersion+":"+draftFile)
				if err != nil || !json.Valid([]byte(raw)) {
					return nil, err
				}
				return json.RawMessage(raw), nil
			})
		}
		out = append(out, info)
	}
	return out, nil
}

// draftRef is where a branch is, and when that commit was made (RFC 3339).
type draftRef struct{ commit, date string }

// draftRefsLocked is the default branch and the branches of the drafts, here and as origin
// had them last, by their full names. It is one git command for all.
func (r *Repo) draftRefsLocked() (map[string]draftRef, error) {
	out, err := run(r.mainDir, "for-each-ref", "--format=%(refname) %(objectname) %(committerdate:iso-strict)",
		"refs/heads/"+r.defaultBranch, "refs/heads/"+r.draftPrefix+"/", "refs/heads/"+r.metaBranch(""), "refs/remotes/origin/"+r.draftPrefix+"/")
	if err != nil {
		return nil, err
	}
	refs := map[string]draftRef{}
	for line := range strings.Lines(out) {
		if f := strings.Fields(line); len(f) == 3 {
			refs[f[0]] = draftRef{f[1], f[2]}
		}
	}
	return refs, nil
}
