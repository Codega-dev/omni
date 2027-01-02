package gitrepo

import "strings"

// TimesResult says when every file of a worktree last changed.
type TimesResult struct {
	Head string `json:"head"`
	// Files maps a path to the RFC3339 time of the newest commit that changed it.
	// Files that were deleted since are in it too.
	Files map[string]string `json:"files"`
}

// Times answers, in one walk of the worktree's history, what Log with limit 1
// answers for one file, for all of them. An empty worktree is the default branch.
//
// A merge counts for no file: what it brings has the times of its own commits. (Log
// names a merge in the one case that it left a file unlike both sides.)
//
// **Ensures:** Files is never nil.
// **On error:** an unknown worktree or a failing git call returns an error.
func (r *Repo) Times(worktree string) (TimesResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	res := TimesResult{Files: map[string]string{}}
	dir, err := r.checkWorktree(worktree)
	if err != nil {
		return res, err
	}
	head, err := run(dir, "rev-parse", "HEAD")
	if err != nil {
		return res, err
	}
	res.Head = strings.TrimSpace(head)
	out, err := run(dir, "log", "-z", "--no-merges", "--no-renames", "--name-only", "--pretty=format:%x1e%cI", res.Head)
	if err != nil {
		return res, err
	}
	for _, commit := range strings.Split(out, "\x1e")[1:] {
		at, names, _ := strings.Cut(commit, "\n")
		for _, name := range strings.Split(names, "\x00") {
			if _, ok := res.Files[name]; !ok && name != "" {
				res.Files[name] = at
			}
		}
	}
	return res, nil
}
