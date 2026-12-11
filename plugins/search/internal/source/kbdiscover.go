package source

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DiscoverKBRepos scans checkout roots for knowledge-base trees and returns
// one folder-driver spec per repo that has one.
//
// Roots is a comma-separated list of directories; each immediate
// subdirectory that contains a docs/kb tree becomes a source:
//
//	kb-<dirname> → folder:<root>/<dirname>/docs/kb, markdown only
//
// A root that cannot be listed is skipped, not failed: kb roots are
// environment-dependent (a WSL /mnt/c path in a shared config means nothing
// on the production box), so a missing root must read as "nothing to find
// here" rather than a startup failure. What WAS found is reported by the
// caller's converge log lines, so a typo'd root still reads as a missing
// kb-* source rather than silent success.
//
// A linked git worktree is skipped. Its .git is a file (a gitdir pointer)
// rather than a directory, and its kb tree is a branch's copy of a repo
// already indexed through its main checkout; indexing each one would hold
// the same pages once per worktree, which on a box running plan tasks is
// hundreds of copies.
//
// Covered holds declared folder-driver paths. A kb tree at or under one of
// them is skipped: the declared source already sweeps those files, and a
// second source would index every page twice under a different id. Only
// folder paths participate — a git-driver source names a remote the plugin
// cannot compare local paths against, so a repo served over git and also
// listed under a kb root would double-index; don't configure both.
//
// The returned specs carry OriginKBAuto, so converge owns them the way it
// owns SEARCH_SOURCES entries: a tree that appears is created, one that
// disappears (or falls under a newly declared source) is dropped with its
// documents. Runtime sources from search.source.add are never touched.
func DiscoverKBRepos(roots string, covered []string) ([]Spec, error) {
	var out []Spec
	for _, root := range strings.Split(roots, ",") {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
				continue
			}
			kbPath := filepath.Join(root, entry.Name(), "docs", "kb")
			if st, err := os.Stat(kbPath); err != nil || !st.IsDir() {
				continue
			}
			if isLinkedWorktree(filepath.Join(root, entry.Name())) {
				continue
			}
			if isCovered(covered, kbPath) {
				continue
			}
			spec := Spec{
				ID:       "kb-" + entry.Name(),
				Driver:   DriverFolder,
				Location: map[string]string{"path": kbPath},
				Types:    map[string]string{".md": "markdown"},
				Origin:   OriginKBAuto,
			}.WithDefaults()
			if err := spec.Validate(); err != nil {
				return nil, err
			}
			out = append(out, spec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// isLinkedWorktree reports whether dir is a linked git worktree: git writes
// its .git as a regular file holding "gitdir: <path>", where a main checkout
// has a .git directory. A dir with no .git at all is not a worktree.
func isLinkedWorktree(dir string) bool {
	st, err := os.Lstat(filepath.Join(dir, ".git"))
	return err == nil && st.Mode().IsRegular()
}

// isCovered reports whether kbPath is at or under any of the declared folder
// paths, comparing cleaned absolute-or-as-given strings. Both sides come
// from operator configuration for the same machine, so no symlink
// resolution or volume canonicalization — Clean plus a Rel check.
func isCovered(covered []string, kbPath string) bool {
	cleanKB := filepath.Clean(kbPath)
	for _, c := range covered {
		if c == "" {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(c), cleanKB)
		if err != nil {
			continue
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
