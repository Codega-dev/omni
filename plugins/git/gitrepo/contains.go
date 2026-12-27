package gitrepo

import (
	"fmt"
	"strings"
)

// Contains statuses.
const (
	// ContainsYes: the commit is in trunk's history.
	ContainsYes = "contained"
	// ContainsNo: the commit is known, and origin's trunk does not have it.
	ContainsNo = "not_contained"
	// ContainsUnknown: neither this clone nor a branch on origin has a commit
	// with that id. It may be mistyped, or have been deleted with its draft.
	ContainsUnknown = "unknown"
)

// ContainsResult is Contains' answer.
type ContainsResult struct {
	Status string `json:"status"`
	// Trunk is the trunk commit the answer was checked against.
	Trunk string `json:"trunk"`
}

// Contains reports whether commit is in trunk's history. Publishing merges a
// draft and never rewrites it, so a draft's head is contained from the moment
// its publish lands, also after the draft is deleted.
//
// **Requires:** commit is a full commit id.
// **Ensures:** only ContainsYes is answered from the clone alone; the other
// two are given after fetching origin, so a trunk that moved elsewhere is
// seen. No branch, worktree or file changes.
// **On error:** a malformed id, or origin could not be fetched when the clone
// alone could not answer yes. An error says nothing about the commit.
func (r *Repo) Contains(commit string) (ContainsResult, error) {
	if !isVersion(commit) {
		return ContainsResult{}, fmt.Errorf("gitrepo: %q is not a full commit id", commit)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	res, err := r.containsLocked(commit, "refs/heads/"+r.defaultBranch)
	if err != nil || res.Status == ContainsYes {
		return res, err
	}
	if _, err := run(r.mainDir, "fetch", "origin"); err != nil {
		return ContainsResult{}, fmt.Errorf("gitrepo: fetch: %w", err)
	}
	return r.containsLocked(commit, "refs/remotes/origin/"+r.defaultBranch)
}

// containsLocked is Contains against one ref, from the clone alone.
func (r *Repo) containsLocked(commit, ref string) (ContainsResult, error) {
	out, err := run(r.mainDir, "rev-parse", "--verify", ref)
	if err != nil {
		return ContainsResult{}, err
	}
	res := ContainsResult{Status: ContainsUnknown, Trunk: strings.TrimSpace(out)}
	known, err := r.knowsCommitLocked(commit)
	if err != nil || !known {
		return res, err
	}
	in, err := r.inHistoryLocked(commit, res.Trunk)
	if err != nil {
		return ContainsResult{}, err
	}
	res.Status = ContainsNo
	if in {
		res.Status = ContainsYes
	}
	return res, nil
}

// knowsCommitLocked reports whether the clone holds a commit with this id,
// without asking origin for it.
func (r *Repo) knowsCommitLocked(sha string) (bool, error) {
	info, err := checkBlobs(r.mainDir, []string{sha}, false)
	if err != nil {
		return false, err
	}
	return info[sha].typ == "commit", nil
}

// inHistoryLocked reports whether commit is tip or an ancestor of it. Unlike
// merge-base --is-ancestor, whose "no" is a failed command, a git failure
// here is an error.
//
// **Requires:** the clone holds both commits.
func (r *Repo) inHistoryLocked(commit, tip string) (bool, error) {
	out, err := run(r.mainDir, "rev-list", "-n1", commit, "^"+tip)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(out) == "", nil
}
