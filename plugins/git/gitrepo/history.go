package gitrepo

import (
	"fmt"
	"slices"
	"strings"
)

// CommitEntry is one commit touching a path, newest first.
type CommitEntry struct {
	Sha     string `json:"sha"`
	Date    string `json:"date"`    // RFC3339 author date
	Message string `json:"message"` // subject line
	Author  string `json:"author"`  // the author's name as the commit has it
	// Version is the file as this commit left it, for git.read and git.read_many: ""
	// where the commit deleted it.
	Version string `json:"version"`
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
	dir, err := r.checkWorktree(worktree)
	if err != nil {
		return nil, err
	}
	if _, err := safeJoin(dir, path); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > maxLogEntries {
		limit = maxLogEntries
	}
	out, err := run(dir, "log",
		fmt.Sprintf("-n%d", limit),
		"--raw", "--no-abbrev", "--no-renames",
		"--pretty=format:%x1e%H%x1f%cI%x1f%an%x1f%s",
		"--", path)
	if err != nil {
		return nil, err
	}
	var entries []CommitEntry
	for _, rec := range strings.Split(out, "\x1e") {
		rec, raw, _ := strings.Cut(rec, "\n")
		fields := strings.SplitN(rec, "\x1f", 4)
		if len(fields) != 4 {
			continue
		}
		entries = append(entries, CommitEntry{
			Sha:     fields[0],
			Date:    fields[1],
			Author:  fields[2],
			Message: fields[3],
			Version: rawVersion(raw),
		})
		if raw == "" { // a merge, which has no diff
			if v, err := run(dir, "rev-parse", "--verify", "--quiet", fields[0]+":"+path); err == nil {
				entries[len(entries)-1].Version = strings.TrimSpace(v)
			}
		}
	}
	if entries == nil {
		entries = []CommitEntry{}
	}
	return entries, nil
}

// rawVersion is the new blob id in the first line of git's --raw output (":<mode>
// <mode> <old> <new> <status>\t<path>"), "" for a file that is gone.
func rawVersion(raw string) string {
	f := strings.Fields(raw)
	if len(f) < 5 {
		return ""
	}
	return blobOrNone(f[3])
}

// FileVersion is one version of a file on a branch, as the branch got it: a
// commit made on it, or a merge into it with all that the merge brought.
type FileVersion struct {
	Sha     string `json:"sha"`
	Date    string `json:"date"` // RFC3339 commit date
	Message string `json:"message"`
	Author  string `json:"author"` // who made the commit; of a merge, who merged
	// Authors are the people whose changes to the file a merge brought, the
	// latest first; of any other commit, its author.
	Authors []string `json:"authors"`
	// Version is the blob id of the file after the commit, "" when the commit
	// deleted it, and Before its id until then, "" when it is new.
	Version string `json:"version"`
	Before  string `json:"before"`
	// Diff is the unified diff from Before to Version, cut at maxShowBytes, and
	// "" for the versions after maxVersionsDiff.
	Diff string `json:"diff"`
}

// maxVersionsDiff bounds the diffs of one Versions answer together.
const maxVersionsDiff = 2 << 20

// Versions returns the versions the file at path has had in worktree, newest
// first: only commits made on the branch itself count (git's first parents), so
// a merged draft is one version, however many commits it had. When the last of
// them has a Before, there are older ones than the limit lets through.
//
// Blobs a partial clone lacks are fetched together, once.
//
// **Ensures:** a path the branch never had yields no versions, not an error.
func (r *Repo) Versions(worktree, path string, limit int) ([]FileVersion, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir, err := r.checkWorktree(worktree)
	if err != nil {
		return nil, err
	}
	if _, err := safeJoin(dir, path); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > maxLogEntries {
		limit = maxLogEntries
	}
	// NUL cannot be in a message, a name or a text diff, so it parts the fields.
	walk := func(n int, format string, show ...string) ([]string, error) {
		args := append([]string{"--literal-pathspecs", "log", fmt.Sprintf("-n%d", n),
			"--first-parent", "--diff-merges=first-parent", "--no-renames", "--no-color", "--no-ext-diff",
			"--format=" + format}, show...)
		out, err := run(dir, append(args, "--", path)...)
		if err != nil || out == "" {
			return nil, err
		}
		return strings.Split(out, "\x00")[1:], nil
	}
	const fields = 6
	recs, err := walk(limit, "%x00%H%x00%cI%x00%an%x00%P%x00%B%x00", "--raw", "--no-abbrev")
	if err != nil {
		return nil, err
	}
	list := []FileVersion{}
	var blobs []string
	for ; len(recs) >= fields; recs = recs[fields:] {
		v := FileVersion{Sha: recs[0], Date: recs[1], Author: recs[2], Message: strings.TrimSpace(recs[4]), Authors: []string{recs[2]}}
		// ":<mode> <mode> <before> <after> <status>\t<path>"
		if f := strings.Fields(recs[5]); len(f) > 4 {
			v.Before, v.Version = blobOrNone(f[2]), blobOrNone(f[3])
		}
		for _, id := range []string{v.Before, v.Version} {
			if id != "" && !slices.Contains(blobs, id) {
				blobs = append(blobs, id)
			}
		}
		if parents := strings.Fields(recs[3]); len(parents) > 1 {
			if v.Authors, err = authorsOf(dir, parents[0], v.Sha, path); err != nil {
				return nil, err
			}
			if len(v.Authors) == 0 {
				v.Authors = []string{v.Author} // the merge itself changed the file
			}
		}
		list = append(list, v)
	}
	if len(list) == 0 {
		return list, nil
	}
	if len(blobs) > 0 {
		if _, err := r.blobSizesLocked(blobs); err != nil {
			return nil, err
		}
	}
	diffs, err := walk(len(list), "%x00%H%x00", "-p")
	if err != nil {
		return nil, err
	}
	total := 0
	for i := 0; i < len(list) && 2*i+1 < len(diffs) && total < maxVersionsDiff; i++ {
		list[i].Diff = cutDiff(strings.TrimLeft(diffs[2*i+1], "\n"))
		total += len(list[i].Diff)
	}
	return list, nil
}

// blobOrNone is a blob id of git's raw diff, "" for its row of zeros.
func blobOrNone(id string) string {
	if strings.Trim(id, "0") == "" {
		return ""
	}
	return id
}

// authorsOf are the names of the authors of the commits a merge brought to its
// first parent that changed path, the latest first, each once.
func authorsOf(dir, first, merge, path string) ([]string, error) {
	out, err := run(dir, "--literal-pathspecs", "log", "--no-merges", "--format=%an", first+".."+merge, "--", path)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range strings.Split(out, "\n") {
		if n = strings.TrimSpace(n); n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names, nil
}

// Show returns the unified diff of sha restricted to path. The sha must be
// hex — it interpolates into the command line, and anything else is
// rejected rather than passed to git (no shell is involved, but option
// injection through a leading dash is still worth closing).
func (r *Repo) Show(worktree, sha, path string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir, err := r.checkWorktree(worktree)
	if err != nil {
		return "", err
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
	return cutDiff(out), nil
}

// cutDiff is a diff no longer than maxShowBytes, with a mark where it was cut.
func cutDiff(diff string) string {
	if len(diff) > maxShowBytes {
		return strings.ToValidUTF8(diff[:maxShowBytes], "") + "\n…[truncated]"
	}
	return diff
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
