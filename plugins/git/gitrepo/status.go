package gitrepo

import (
	"fmt"
	"strings"
	"time"
)

// Status is what an operator looks at to see whether a clone follows its remote.
type Status struct {
	Branch  string    `json:"branch"` // the default branch
	Commit  string    `json:"commit"` // what it is at here
	Subject string    `json:"subject"`
	Author  string    `json:"author"`
	At      time.Time `json:"at"`
	// Ahead and Behind compare the clone with origin as it was fetched last. Ahead
	// is not zero only when origin's history was rewritten.
	Ahead  int `json:"ahead"`
	Behind int `json:"behind"`
	Drafts int `json:"drafts"`
}

// Status reads the clone; it does not ask origin.
func (r *Repo) Status() (Status, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := Status{Branch: r.defaultBranch}
	out, err := run(r.mainDir, "log", "-1", "--format=%H%x00%s%x00%an%x00%cI", "refs/heads/"+r.defaultBranch)
	if err != nil {
		return s, err
	}
	f := strings.Split(strings.TrimSpace(out), "\x00")
	if len(f) != 4 {
		return s, fmt.Errorf("gitrepo: status: unexpected answer of git log")
	}
	s.Commit, s.Subject, s.Author = f[0], f[1], f[2]
	if s.At, err = time.Parse(time.RFC3339, f[3]); err != nil {
		return s, fmt.Errorf("gitrepo: status: %w", err)
	}
	out, err = run(r.mainDir, "rev-list", "--left-right", "--count", "refs/heads/"+r.defaultBranch+"...refs/remotes/origin/"+r.defaultBranch)
	if err != nil {
		return s, err
	}
	if _, err := fmt.Sscan(out, &s.Ahead, &s.Behind); err != nil {
		return s, fmt.Errorf("gitrepo: status: %w", err)
	}
	wts, err := r.worktreesLocked()
	s.Drafts = len(wts)
	return s, err
}

// Follow puts the default branch at origin's, whatever that takes: where Pull stops
// because origin's history was rewritten, it drops the commits that only this clone
// has. Drafts are not touched.
func (r *Repo) Follow() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.endMergeLocked(); err != nil {
		return err
	}
	return r.syncMainLocked()
}
