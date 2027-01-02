package gitrepo

import (
	"crypto/sha1" //nolint:gosec // git object ids are SHA-1; this is not a security use
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Version returns the version of a file's exact bytes: the git blob id,
// sha1("blob " + len + "\0" + bytes) in hex, which is what `git hash-object`
// prints in a SHA-1 repository. It is the single version function: every
// handler that reports a version computes it here, from the bytes it serves.
//
// A version names content, not a location: equal bytes give equal versions.
// The empty string means "the file does not exist" and is never returned
// for real bytes (empty content has the well-known e69de29... id).
func Version(b []byte) string {
	h := sha1.New() //nolint:gosec // see import
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// isVersion reports whether s is a well-formed version: 40 lowercase hex
// characters. Anything else never reaches git (a leading dash or a ref name
// would otherwise change what cat-file reads).
func isVersion(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// ReadVersion returns the bytes of the blob whose version is v, from the
// object store shared by the main checkout and every draft worktree. In a
// partial clone a blob that is not local is fetched from origin on demand.
//
// **Requires:** v is a 40-character lowercase hex blob id.
// **Ensures:** the returned bytes hash back to v.
// **On error:** a malformed v, an unknown object, or an id that names
// something other than a blob returns an error and no bytes.
func (r *Repo) ReadVersion(v string) ([]byte, error) {
	if !isVersion(v) {
		return nil, fmt.Errorf("gitrepo: invalid version %q", v)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out, err := run(r.mainDir, "cat-file", "blob", v)
	if err != nil {
		return nil, fmt.Errorf("gitrepo: unknown version %q", v)
	}
	return []byte(out), nil
}

// LsFile is one tracked file reported by Ls.
type LsFile struct {
	Path    string `json:"path"`
	Version string `json:"version"`
	Size    int64  `json:"size"`
}

// LsResult is the answer to Ls: the commit listed and its files, sorted by path.
type LsResult struct {
	Head  string   `json:"head"`
	Files []LsFile `json:"files"`
}

// checkWorktree resolves a worktree id to its directory: "" and the default
// branch's name are the main checkout, anything else a draft (draftDirLocked).
// The caller holds r.mu.
//
// **invariant:** every read of a worktree a caller names goes through here.
func (r *Repo) checkWorktree(worktree string) (string, error) {
	if worktree == "" || worktree == r.defaultBranch {
		return r.mainDir, nil
	}
	return r.draftDirLocked(worktree)
}

// Ls lists every tracked file at the worktree's HEAD (`git ls-tree -r -l`),
// restricted to paths under prefix when prefix is set. Submodule entries are
// skipped. An empty worktree is the default branch. No path has a NUL byte in it, so a
// prefix with one asks for the head alone, which costs next to nothing.
//
// **Ensures:** Files is never nil; each Version is the blob id of the bytes
// committed at HEAD, so it equals Version of that file's content.
// **On error:** an unknown worktree or a failing git call returns an error.
func (r *Repo) Ls(worktree, prefix string) (LsResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir, err := r.checkWorktree(worktree)
	if err != nil {
		return LsResult{}, err
	}
	head, err := run(dir, "rev-parse", "HEAD")
	if err != nil {
		return LsResult{}, err
	}
	if strings.Contains(prefix, "\x00") {
		return LsResult{Head: strings.TrimSpace(head), Files: []LsFile{}}, nil
	}
	out, err := run(dir, "ls-tree", "-r", "-l", "-z", "HEAD")
	if err != nil {
		return LsResult{}, err
	}
	prefix = strings.TrimLeft(prefix, "/")
	files := []LsFile{}
	for _, rec := range strings.Split(out, "\x00") {
		// "<mode> SP <type> SP <object> SP <size, padded> TAB <path>"
		meta, path, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		if len(f) != 4 || f[1] != "blob" {
			continue
		}
		if prefix != "" && !strings.HasPrefix(path, prefix) {
			continue
		}
		size, _ := strconv.ParseInt(f[3], 10, 64)
		files = append(files, LsFile{Path: path, Version: f[2], Size: size})
	}
	return LsResult{Head: strings.TrimSpace(head), Files: files}, nil
}

// Change is one file a draft changed relative to trunk.
type Change struct {
	Path string `json:"path"`
	// Status is "A", "M" or "D".
	Status string `json:"status"`
	// Version is the file's version at the draft head; "" for a D.
	Version string `json:"version"`
	// OldVersion is the file's version at the merge base; "" for an A.
	OldVersion string `json:"old_version"`
}

// ChangesResult is the answer to Changes.
type ChangesResult struct {
	Head  string   `json:"head"`  // the draft's HEAD commit
	Trunk string   `json:"trunk"` // the local trunk commit at the time of the call
	Base  string   `json:"base"`  // merge base of trunk and head
	Files []Change `json:"files"`
}

// Changes reports the draft's own changes: the files that differ between the
// merge base with trunk and the draft's HEAD, one status per path (renames are
// reported as a D and an A). Trunk moving on after the draft was cut does not
// show up as changes. For the default branch itself the result is empty.
//
// **Requires:** worktree names an existing worktree (or is empty/trunk).
// **Ensures:** Files is never nil and is sorted by path; a "D" has an empty
// Version and an "A" has an empty OldVersion.
// **On error:** an unknown worktree or a failing git call returns an error.
func (r *Repo) Changes(worktree string) (ChangesResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dir, err := r.checkWorktree(worktree)
	if err != nil {
		return ChangesResult{}, err
	}
	at, err := run(dir, "rev-parse", "HEAD", "refs/heads/"+r.defaultBranch)
	if err != nil {
		return ChangesResult{}, err
	}
	head, trunk, _ := strings.Cut(strings.TrimSpace(at), "\n")
	res, err := r.changes.get(worktree, head+" "+trunk, func() (ChangesResult, error) { return changesBetween(dir, head, trunk) })
	res.Files = slices.Clone(res.Files) // the caller's own
	return res, err
}

// changesBetween is Changes for the draft commit head in dir.
func changesBetween(dir, head, trunk string) (ChangesResult, error) {
	base, err := run(dir, "merge-base", trunk, head)
	if err != nil {
		return ChangesResult{}, fmt.Errorf("gitrepo: merge-base: %w", err)
	}
	base = strings.TrimSpace(base)
	res := ChangesResult{Head: head, Trunk: trunk, Base: base, Files: []Change{}}
	out, err := run(dir, "diff", "--raw", "--no-abbrev", "--no-renames", "-z", base, head)
	if err != nil {
		return ChangesResult{}, err
	}
	// -z raw format: ":<mode> <mode> <old> <new> <status>" NUL path NUL
	parts := strings.Split(out, "\x00")
	for i := 0; i+1 < len(parts); i += 2 {
		f := strings.Fields(strings.TrimPrefix(parts[i], ":"))
		if len(f) != 5 {
			continue
		}
		if f[0] == "160000" || f[1] == "160000" {
			continue // submodule
		}
		c := Change{Path: parts[i+1], Version: f[3], OldVersion: f[2]}
		switch f[4][0] {
		case 'A':
			c.Status, c.OldVersion = "A", ""
		case 'D':
			c.Status, c.Version = "D", ""
		default: // M, T
			c.Status = "M"
		}
		res.Files = append(res.Files, c)
	}
	return res, nil
}
