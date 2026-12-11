package gitrepo

import (
	"fmt"
	"os"
	"strings"
)

// CommitEntry is one commit touching a path, newest first.
type CommitEntry struct {
	Sha     string `json:"sha"`
	Date    string `json:"date"`    // RFC3339 author date
	Message string `json:"message"` // subject line
}

// maxLogEntries caps a single history read; history pages through repeated
// calls when it needs more (none of today's callers do).
const maxLogEntries = 100

// maxShowBytes caps a single-commit diff; larger diffs truncate with a
// marker rather than ballooning a panel payload.
const maxShowBytes = 32 << 10

// Log returns the commits touching path in worktree, newest first. Empty
// worktree reads the main checkout. An unknown path yields no entries,
// not an error — a page created after the last commit simply has no
// history yet.
func (r *Repo) Log(worktree, path string, limit int) ([]CommitEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir := r.dirFor(worktree)
	if worktree != "" && worktree != r.defaultBranch {
		if _, err := os.Stat(dir); err != nil {
			return nil, fmt.Errorf("gitrepo: unknown worktree %q", worktree)
		}
	}
	if _, err := safeJoin(dir, path); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > maxLogEntries {
		limit = maxLogEntries
	}
	out, err := run(dir, "log",
		fmt.Sprintf("-n%d", limit),
		"--pretty=format:%H%x1f%cI%x1f%s%x1e",
		"--", path)
	if err != nil {
		return nil, err
	}
	var entries []CommitEntry
	for _, rec := range strings.Split(out, "\x1e") {
		rec = strings.TrimSpace(rec)
		if rec == "" {
			continue
		}
		fields := strings.SplitN(rec, "\x1f", 3)
		if len(fields) != 3 {
			continue
		}
		entries = append(entries, CommitEntry{
			Sha:     fields[0],
			Date:    fields[1],
			Message: fields[2],
		})
	}
	if entries == nil {
		entries = []CommitEntry{}
	}
	return entries, nil
}

// Show returns the unified diff of sha restricted to path. The sha must be
// hex — it interpolates into the command line, and anything else is
// rejected rather than passed to git (no shell is involved, but option
// injection through a leading dash is still worth closing).
func (r *Repo) Show(worktree, sha, path string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir := r.dirFor(worktree)
	if worktree != "" && worktree != r.defaultBranch {
		if _, err := os.Stat(dir); err != nil {
			return "", fmt.Errorf("gitrepo: unknown worktree %q", worktree)
		}
	}
	if _, err := safeJoin(dir, path); err != nil {
		return "", err
	}
	if !isHexSha(sha) {
		return "", fmt.Errorf("gitrepo: invalid sha %q", sha)
	}
	out, err := run(dir, "show", "--pretty=format:", "--no-ext-diff", sha, "--", path)
	if err != nil {
		return "", err
	}
	if len(out) > maxShowBytes {
		out = out[:maxShowBytes] + "\n…[truncated]"
	}
	return out, nil
}

// isHexSha reports whether s looks like a commit id: hex, 7–40 chars.
func isHexSha(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}
