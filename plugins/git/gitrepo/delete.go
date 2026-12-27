package gitrepo

import (
	"errors"
	"fmt"
)

// DeleteDeleted is the answer to a guarded delete that removed the draft. A
// draft that is not at the expected commit answers PublishMoved, as a publish
// does.
const DeleteDeleted = "deleted"

// DeleteResult is DeleteWorktreeAt's answer.
type DeleteResult struct {
	// Status is DeleteDeleted or PublishMoved.
	Status string `json:"status"`
	// Head is the commit the draft is at instead (moved).
	Head string `json:"head,omitempty"`
}

// DeleteWorktree removes a draft worktree, its local branch, its details
// branch, and (best effort) both origin branches, whatever the draft holds.
//
// **On error:** an unknown draft, or its worktree could not be removed.
func (r *Repo) DeleteWorktree(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir, err := r.draftDirLocked(id)
	if err != nil {
		return err
	}
	branch := r.draftPrefix + "/" + id
	if err := r.removeDraftLocked(dir, branch); err != nil {
		return err
	}
	_, _ = run(r.mainDir, "push", "origin", "--delete", branch)
	r.dropMetaLocked(id, true)
	return nil
}

// DeleteWorktreeAt is DeleteWorktree for a caller that looked at the draft
// first: it deletes only if the draft is still the commit the caller saw.
//
// **Requires:** id names a draft; expectHead is set.
// **Ensures:**
//   - expectHead is checked first, under the repo lock: a different head
//     answers "moved" with nothing deleted, here or on origin.
//   - Work only origin has counts too. If its branch holds a commit that is
//     not in expectHead's history, the answer is "moved" with that commit.
//   - Origin's branch goes first, and only if it is still where the check
//     found it, so a push landing in between is kept.
//   - "deleted" means the draft is gone here and on origin. Its details are
//     not part of the check and go with it, best effort on origin.
//
// **On error:** an unknown draft, or origin could not be asked or refused the
// delete (nothing was deleted), or the worktree could not be removed (origin's
// branch is gone; the same call can be made again).
func (r *Repo) DeleteWorktreeAt(id, expectHead string) (DeleteResult, error) {
	if expectHead == "" {
		return DeleteResult{}, errors.New("gitrepo: a guarded delete needs expect_head")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	dir, err := r.draftDirLocked(id)
	if err != nil {
		return DeleteResult{}, err
	}
	branch := r.draftPrefix + "/" + id
	head, err := r.refShaLocked("refs/heads/" + branch)
	if err != nil {
		return DeleteResult{}, err
	}
	if head == "" {
		return DeleteResult{}, fmt.Errorf("gitrepo: unknown draft %q", id)
	}
	if head != expectHead {
		return DeleteResult{Status: PublishMoved, Head: head}, nil
	}
	moved, err := r.deleteOriginBranchLocked(branch, head)
	if err != nil {
		return DeleteResult{}, err
	}
	if moved != "" {
		return DeleteResult{Status: PublishMoved, Head: moved}, nil
	}
	if err := r.removeDraftLocked(dir, branch); err != nil {
		return DeleteResult{}, err
	}
	r.dropMetaLocked(id, true)
	return DeleteResult{Status: DeleteDeleted}, nil
}

// removeDraftLocked removes a draft's worktree and local branch.
func (r *Repo) removeDraftLocked(dir, branch string) error {
	if _, err := run(r.mainDir, "worktree", "remove", "--force", dir); err != nil {
		return fmt.Errorf("gitrepo: worktree remove: %w", err)
	}
	_, _ = run(r.mainDir, "branch", "-D", branch)
	return nil
}

// deleteOriginBranchLocked deletes branch on origin if everything it holds is
// in head's history. A branch origin does not have (a draft never pushed) is
// already deleted.
//
// **Ensures:** moved is "" once origin has no such branch, else the commit it
// is at, and the branch is untouched.
// **On error:** origin could not be asked or refused; the branch is untouched
// as far as origin has said.
func (r *Repo) deleteOriginBranchLocked(branch, head string) (moved string, err error) {
	at, err := r.originHeadLocked(branch)
	if err != nil {
		return "", fmt.Errorf("gitrepo: ask origin for %s: %w (nothing was deleted)", branch, err)
	}
	if at == "" {
		return "", nil
	}
	if at != head {
		switch known, err := r.knowsCommitLocked(at); {
		case err != nil:
			return "", err
		case !known:
			return at, nil
		}
		if in, err := r.inHistoryLocked(at, head); err != nil {
			return "", err
		} else if !in {
			return at, nil
		}
	}
	ref := "refs/heads/" + branch
	// The lease makes origin compare and delete in one step.
	_, perr := run(r.mainDir, "push", "-q", "--force-with-lease="+ref+":"+at, "origin", ":"+ref)
	if perr == nil {
		return "", nil
	}
	now, err := r.originHeadLocked(branch)
	switch {
	case err == nil && now == "":
		return "", nil // it landed, or someone else deleted it
	case err == nil && now != at:
		return now, nil
	}
	return "", fmt.Errorf("gitrepo: delete %s on origin: %w (nothing was deleted here)", branch, perr)
}
