package gitrepo

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// ErrRenameUnsupported refuses a Commit that contains a rename op. The op's
// shape is fixed, but it stays unavailable until callers can rewrite the
// links a rename breaks. Rename (git.rename) keeps working for the Files page.
var ErrRenameUnsupported = errors.New("git.commit: rename is not available yet")

// Commit op kinds.
const (
	OpWrite  = "write"
	OpRemove = "remove"
	OpRename = "rename"
)

// Commit statuses. A refusal the caller can act on is an answer with a
// status, not an error, because a plugin error carries no data.
const (
	StatusCommitted = "committed"
	StatusStale     = "stale"
	StatusMoved     = "moved"
	// StatusConflict: a MergeTrunk commit has conflicted files its ops do not
	// resolve. Nothing was written.
	StatusConflict = "conflict"
	// StatusTrunkMoved: MergeTrunk names a commit that is not on trunk (even
	// after fetching origin). Nothing was written; Trunk is origin's trunk now.
	StatusTrunkMoved = "trunk_moved"
)

// CommitOp is one change in a Commit.
type CommitOp struct {
	// Op is OpWrite, OpRemove or OpRename.
	Op string
	// Path is the file a write or remove touches, relative to the repo root
	// with forward slashes. A remove of a folder removes everything under it.
	Path string
	// Content is the bytes a write puts at Path (parent folders are created).
	Content []byte
	// Base, when set, is the version the caller read: the op applies only if
	// the file's current version equals it ("" = the file must not exist).
	// For a rename it guards From. Nil means "don't check".
	Base *string
	// From and To are a rename's source and destination.
	From, To string
}

// CommitRequest is the input to Commit.
type CommitRequest struct {
	// Worktree is the draft to commit to; "" (or the default branch's name)
	// starts a new draft.
	Worktree string
	// From, for a new draft only, is the trunk commit to branch from
	// (default: the local trunk now). It must be on trunk.
	From string
	// ExpectHead, for an existing draft only, refuses the commit with
	// StatusMoved unless the draft's HEAD is this commit.
	ExpectHead string
	// DraftName, for a new draft only, replaces the default id (the slug of
	// the name, with no user prefix). Ignored for an existing draft.
	DraftName string
	// Message is the commit message; required and non-blank. Its first line
	// names a new draft.
	Message string
	// AuthorName and AuthorEmail author the commit.
	AuthorName, AuthorEmail string
	// Ops apply in order. A path appears in at most one op.
	Ops []CommitOp
	// MergeTrunk, for an existing draft only, makes the commit a merge: the
	// draft's head is the first parent and this trunk commit (a full id that
	// is on trunk, normally the Trunk a Publish conflict named) the second.
	// Files git merges cleanly take its result; every conflicted file must be
	// resolved by a write or remove op, else the answer is StatusConflict. A
	// remove may name a file that only trunk still has.
	// Ops may be empty. The details branch is never touched.
	MergeTrunk string
	// Meta, for a new draft only, are extra details ops written with the
	// draft's first details commit. A new draft always gets a draft.json
	// (creator, created time, name, no assignee); a Meta put of draft.json
	// replaces that default.
	Meta []MetaOp
	// AllowEmpty, for a new draft only, permits a commit with no ops: the
	// draft gets one empty commit, so it has a first commit of its own (the
	// source of its creator and created time) before anything is saved to
	// it. Without it a commit with no ops is an error.
	AllowEmpty bool
}

// StaleFile is one op whose Base no longer matches.
type StaleFile struct {
	Path    string `json:"path"`
	Base    string `json:"base"`
	Current string `json:"current"`
}

// CommitResult is Commit's answer. Status says which fields are set:
//   - StatusCommitted: Worktree, Branch, Commit, Created, Pushed (always true:
//     a commit origin lacks is rolled back) and Versions (each touched path's
//     new version, "" for a removed path).
//   - StatusStale: Worktree ("" when no draft was created), Head (the commit
//     the bases were checked against) and Stale. Nothing was written.
//   - StatusMoved: Worktree and Head (the draft's actual HEAD). Nothing was
//     written.
//   - StatusConflict (MergeTrunk): Worktree, Head, Trunk (the commit asked
//     for) and Files, the conflicted paths no op resolves, each with its base,
//     draft and trunk versions. Nothing was written.
//   - StatusTrunkMoved (MergeTrunk): Worktree, Head and Trunk (origin's trunk
//     now). Nothing was written.
//
// On StatusCommitted, Merged is true when the commit has MergeTrunk as its
// second parent (false when the draft already contained that commit, which
// makes it an ordinary commit).
type CommitResult struct {
	Status   string            `json:"status"`
	Worktree string            `json:"worktree"`
	Branch   string            `json:"branch,omitempty"`
	Commit   string            `json:"commit,omitempty"`
	Created  bool              `json:"created,omitempty"`
	Pushed   bool              `json:"pushed,omitempty"`
	Versions map[string]string `json:"versions,omitempty"`
	Head     string            `json:"head,omitempty"`
	Stale    []StaleFile       `json:"stale,omitempty"`
	Merged   bool              `json:"merged,omitempty"`
	Trunk    string            `json:"trunk,omitempty"`
	Files    []ConflictFile    `json:"files,omitempty"`
}

// Commit applies several ops to a draft as one commit and one push, under
// the repo lock, so no other git operation interleaves. In order it:
// resolves the draft (or picks a new draft's start commit), checks
// ExpectHead, checks every op's Base, creates a new draft's worktree, applies
// the ops, commits once authored as the caller, writes a new draft's first
// details record (see CommitRequest.Meta) and pushes the draft branch.
//
// **invariant:** a draft never holds a commit origin lacks because of Commit,
// and the main checkout is never touched: new drafts branch off trunk in their
// own worktree.
// **invariant:** a draft worktree holds no uncommitted change between calls.
// Commit restores HEAD on entry if a crashed call left one.
//
// **Requires:** a non-blank Message and at least one op (none with MergeTrunk,
// or AllowEmpty on a new draft); paths stay inside the repo and never name .git.
// **Ensures:** on StatusCommitted the commit is on origin's draft branch. On
// StatusStale or StatusMoved nothing changed, locally or on origin.
// **On stale bases:** if any op's Base differs from the file's current
// version, nothing is written and the answer lists every stale op.
// **On a rename op:** ErrRenameUnsupported, nothing written.
// **On any failure after the worktree changed** (an op, the commit, the
// details write or the push): a new draft's worktree, branch and details
// branch are deleted; an existing draft is reset to its old HEAD and cleaned. The error says nothing was saved.
// **On a push refused because origin's draft is ahead:** the draft is brought to origin's
// commit and nothing is saved: StatusMoved with ExpectHead, an error without.
// **With MergeTrunk:** after the checks above, `merge --no-commit --no-ff`
// of that trunk commit runs in the draft's worktree, still under the lock.
// A trunk commit that is not on trunk answers StatusTrunkMoved; conflicted
// files no op resolves answer StatusConflict (merge aborted, draft as it was).
// Bases are checked against the draft's head. A failure after the merge
// started rolls back like any other.
// **On error:** a malformed request, an unknown worktree, an escaping path, a
// refused draft name, or a git failure.
func (r *Repo) Commit(req CommitRequest) (CommitResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.commitLocked(req, false)
}

// treeEntry is one path's entry in a commit's tree.
type treeEntry struct {
	typ string // "blob", "tree" or "commit" (submodule)
	obj string
}

// version is the file version of e: its blob id, or "" when the path is not
// a file (absent, a folder or a submodule).
func (e treeEntry) version() string {
	if e.typ == "blob" {
		return e.obj
	}
	return ""
}

// commitLocked is Commit with r.mu held. allowRename admits rename ops, for
// Rename's single-op path; Commit refuses them.
func (r *Repo) commitLocked(req CommitRequest, allowRename bool) (CommitResult, error) {
	for _, op := range req.Ops {
		if op.Op == OpRename && !allowRename {
			return CommitResult{}, ErrRenameUnsupported
		}
	}
	if strings.TrimSpace(req.Message) == "" {
		return CommitResult{}, fmt.Errorf("gitrepo: commit message is required")
	}
	if req.MergeTrunk != "" && !isVersion(req.MergeTrunk) {
		return CommitResult{}, fmt.Errorf("gitrepo: merge_trunk %q is not a commit id", req.MergeTrunk)
	}
	var ops []CommitOp
	if len(req.Ops) > 0 || (req.MergeTrunk == "" && !req.AllowEmpty) {
		var err error
		if ops, err = normalizeOps(req.Ops); err != nil {
			return CommitResult{}, err
		}
	}
	var err error
	newDraft := req.Worktree == "" || req.Worktree == r.defaultBranch
	if newDraft && req.ExpectHead != "" {
		return CommitResult{}, fmt.Errorf("gitrepo: expect_head applies to an existing draft only")
	}
	if !newDraft && len(req.Meta) > 0 {
		return CommitResult{}, fmt.Errorf("gitrepo: meta applies to a new draft only")
	}
	if newDraft && req.MergeTrunk != "" {
		return CommitResult{}, fmt.Errorf("gitrepo: merge_trunk applies to an existing draft only")
	}
	if req.AllowEmpty && !newDraft {
		return CommitResult{}, fmt.Errorf("gitrepo: allow_empty applies to a new draft only")
	}
	if !newDraft && req.From != "" {
		return CommitResult{}, fmt.Errorf("gitrepo: from applies to a new draft only")
	}

	// 1. Resolve the draft, or the commit a new one starts from.
	var id, dir, branch, start string
	if newDraft {
		if start, err = r.resolveFromLocked(req.From); err != nil {
			return CommitResult{}, err
		}
	} else {
		id = req.Worktree
		if dir, err = r.draftDirLocked(id); err != nil {
			return CommitResult{}, err
		}
		branch = r.draftPrefix + "/" + id
		if err := restoreCleanLocked(dir); err != nil {
			return CommitResult{}, err
		}
		head, err := run(dir, "rev-parse", "HEAD")
		if err != nil {
			return CommitResult{}, err
		}
		start = strings.TrimSpace(head)
		// 2. expect_head.
		if req.ExpectHead != "" && req.ExpectHead != start {
			return CommitResult{Status: StatusMoved, Worktree: id, Head: start}, nil
		}
	}

	// 2b. The trunk commit to merge must be on trunk.
	if req.MergeTrunk != "" {
		if res, ok := r.checkMergeTrunkLocked(req.MergeTrunk, id, start); !ok {
			return res, nil
		}
	}

	// 3. Every base, all or nothing, against the start commit's tree.
	treeDir := r.mainDir
	if !newDraft {
		treeDir = dir
	}
	tree, err := lsPaths(treeDir, start, opPaths(ops))
	if err != nil {
		return CommitResult{}, err
	}
	var stale []StaleFile
	for _, op := range ops {
		guarded := op.Path
		if op.Op == OpRename {
			guarded = op.From
		}
		if op.Base != nil && *op.Base != tree[guarded].version() {
			stale = append(stale, StaleFile{Path: guarded, Base: *op.Base, Current: tree[guarded].version()})
		}
	}
	if len(stale) > 0 {
		return CommitResult{Status: StatusStale, Worktree: id, Head: start, Stale: stale}, nil
	}
	present := tree
	if req.MergeTrunk != "" {
		// A file the draft deleted and trunk changed is resolved by deleting
		// it again: a remove may name what only the merge brings.
		if present, err = lsPaths(treeDir, req.MergeTrunk, opPaths(ops)); err != nil {
			return CommitResult{}, err
		}
		maps.Copy(present, tree)
	}
	if err := checkExistence(ops, present); err != nil {
		return CommitResult{}, err
	}

	// New draft: pick a free id and create its worktree at the start commit.
	created := false
	if newDraft {
		base := defaultDraftID(req.AuthorName, req.AuthorEmail, req.Message)
		if strings.TrimSpace(req.DraftName) != "" {
			base = customDraftID(req.DraftName)
		}
		if err := r.checkDraftID(base); err != nil {
			return CommitResult{}, err
		}
		if id, err = r.pickDraftIDLocked(base); err != nil {
			return CommitResult{}, err
		}
		dir = filepath.Join(r.worktreeRoot, id)
		branch = r.draftPrefix + "/" + id
		if _, err := run(r.mainDir, "worktree", "add", "-q", "-b", branch, dir, start); err != nil {
			r.dropDraftLocked(dir, branch)
			return CommitResult{}, fmt.Errorf("gitrepo: worktree add: %w", err)
		}
		created = true
	}

	// From here on any failure rolls back.
	fail := func(err error) (CommitResult, error) {
		if created {
			r.dropDraftLocked(dir, branch)
			r.dropMetaLocked(id, false)
		} else {
			_, _ = run(dir, "reset", "-q", "--hard", start)
			_, _ = run(dir, "clean", "-q", "-f", "-d")
		}
		return CommitResult{}, fmt.Errorf("%w (nothing was saved)", err)
	}

	// 4a. Fold trunk in, without committing, and see what conflicts.
	merging := false
	if req.MergeTrunk != "" {
		_, merr := runAuthored(dir, req.AuthorName, req.AuthorEmail,
			"merge", "--no-commit", "--no-ff", req.MergeTrunk)
		_, headErr := run(dir, "rev-parse", "-q", "--verify", "MERGE_HEAD")
		merging = headErr == nil
		if merr != nil {
			conflicts := unmergedFiles(dir, true)
			if !merging || len(conflicts) == 0 {
				return fail(merr)
			}
			var open []ConflictFile
			for _, c := range conflicts {
				if !resolvedByOps(c.Path, ops) {
					open = append(open, c)
				}
			}
			if len(open) > 0 {
				_, _ = run(dir, "merge", "--abort")
				_, _ = run(dir, "reset", "-q", "--hard", start)
				_, _ = run(dir, "clean", "-q", "-f", "-d")
				return CommitResult{Status: StatusConflict, Worktree: id, Head: start, Trunk: req.MergeTrunk, Files: open}, nil
			}
		}
	}

	// 4b. Apply the ops.
	if err := applyOps(dir, ops); err != nil {
		return fail(err)
	}

	// 5. One commit (none when the ops changed nothing).
	status, err := run(dir, "status", "--porcelain")
	if err != nil {
		return fail(err)
	}
	if strings.TrimSpace(status) == "" && !merging {
		if created && !req.AllowEmpty {
			return fail(fmt.Errorf("gitrepo: nothing to commit: the changes match trunk"))
		}
		if created {
			if _, err := runAuthored(dir, req.AuthorName, req.AuthorEmail, "commit", "-q", "--allow-empty", "-m", req.Message); err != nil {
				return fail(err)
			}
		}
	} else if _, err := runAuthored(dir, req.AuthorName, req.AuthorEmail, "commit", "-q", "-m", req.Message); err != nil {
		return fail(err)
	}
	headOut, err := run(dir, "rev-parse", "HEAD")
	if err != nil {
		return fail(err)
	}
	head := strings.TrimSpace(headOut)

	// A new draft's first details record (creator, created time) goes in
	// before the draft is pushed, so a draft on origin always has one.
	if created {
		if _, err := r.writeMetaLocked(id, nil, newDraftMeta(id, req), req.AuthorName, req.AuthorEmail, false); err != nil {
			return fail(err)
		}
	}

	// 6. Push (a new draft's details go in the same atomic push). A push
	// that origin reports rejected, or whose outcome can't be confirmed on
	// origin, rolls back: the draft never keeps a commit origin lacks.
	pushArgs := []string{"push", "-q", "-u", "origin", branch}
	if created {
		mref := "refs/heads/" + r.metaBranch(id)
		pushArgs = append(pushArgs, "--atomic", mref+":"+mref)
	}
	if _, perr := run(dir, pushArgs...); perr != nil {
		if got, err := r.originHeadLocked(branch); err != nil || got != head {
			res, ferr := fail(fmt.Errorf("gitrepo: push draft branch: %w", perr))
			if created || err != nil || got == "" || got == start {
				return res, ferr
			}
			at := r.levelWithOriginLocked(branch, start)
			if at == "" {
				return res, ferr
			}
			if _, err := run(dir, "merge", "-q", "--ff-only", at); err != nil {
				return res, ferr
			}
			if req.ExpectHead != "" {
				return CommitResult{Status: StatusMoved, Worktree: id, Head: at}, nil
			}
			return CommitResult{}, fmt.Errorf("gitrepo: origin had a commit of draft %q that was not here; it is now, so try again (nothing was saved)", id)
		}
	}

	after, err := lsPaths(dir, head, opPaths(ops))
	if err != nil {
		// The commit is on origin; only the versions are unknown.
		return CommitResult{}, err
	}
	versions := map[string]string{}
	for _, p := range opPaths(ops) {
		versions[p] = after[p].version()
	}
	return CommitResult{
		Status: StatusCommitted, Worktree: id, Branch: branch, Commit: head,
		Created: created, Pushed: true, Versions: versions, Merged: merging,
	}, nil
}

// levelWithOriginLocked fetches branch, whose commit here is local, and is the commit that
// origin has it at when that is a later one of the same history, else "". Origin is ahead
// where a push landed and nobody could say so at the time: it was undone here, and every
// push after it would be refused.
func (r *Repo) levelWithOriginLocked(branch, local string) string {
	ref := "refs/remotes/origin/" + branch
	if err := fetch(r.mainDir, "-q", "origin", "+refs/heads/"+branch+":"+ref); err != nil {
		return ""
	}
	at, err := r.refShaLocked(ref)
	if err != nil || at == local || !r.isAncestorLocked(local, at) {
		return ""
	}
	return at
}

// checkMergeTrunkLocked reports whether sha is on trunk (local, or origin's
// after a fetch when it is unknown here). When it is not, it returns the
// StatusTrunkMoved answer to send and false. The caller holds r.mu.
func (r *Repo) checkMergeTrunkLocked(sha, id, head string) (CommitResult, bool) {
	onTrunk := func() bool {
		if _, err := run(r.mainDir, "cat-file", "-e", sha+"^{commit}"); err != nil {
			return false
		}
		for _, ref := range []string{"refs/heads/" + r.defaultBranch, "refs/remotes/origin/" + r.defaultBranch} {
			if _, err := run(r.mainDir, "merge-base", "--is-ancestor", sha, ref); err == nil {
				return true
			}
		}
		return false
	}
	if onTrunk() {
		return CommitResult{}, true
	}
	_ = fetch(r.mainDir, "origin") // best effort: trunk may be ahead of this clone
	if onTrunk() {
		return CommitResult{}, true
	}
	tip, _ := run(r.mainDir, "rev-parse", "refs/remotes/origin/"+r.defaultBranch)
	return CommitResult{Status: StatusTrunkMoved, Worktree: id, Head: head, Trunk: strings.TrimSpace(tip)}, false
}

// resolvedByOps reports whether a write or remove op covers p: the path
// itself, or, for a remove, a folder holding it.
func resolvedByOps(p string, ops []CommitOp) bool {
	for _, op := range ops {
		switch op.Op {
		case OpWrite:
			if op.Path == p {
				return true
			}
		case OpRemove:
			if op.Path == p || strings.HasPrefix(p, op.Path+"/") {
				return true
			}
		}
	}
	return false
}

// normalizeOps validates ops and cleans their paths.
//
// **Ensures:** every path is clean, relative, inside the repo and not under
// .git; no path appears twice (a rename counts both ends); a remove's Base
// is never "".
// **On error:** the first malformed op.
func normalizeOps(in []CommitOp) ([]CommitOp, error) {
	if len(in) == 0 {
		return nil, fmt.Errorf("gitrepo: no ops to commit")
	}
	seen := map[string]bool{}
	claim := func(p string) (string, error) {
		c, err := cleanRepoPath(p)
		if err != nil {
			return "", err
		}
		if seen[c] {
			return "", fmt.Errorf("gitrepo: %s appears in more than one op", c)
		}
		seen[c] = true
		return c, nil
	}
	out := make([]CommitOp, 0, len(in))
	for _, op := range in {
		var err error
		switch op.Op {
		case OpWrite:
			op.Path, err = claim(op.Path)
		case OpRemove:
			if op.Base != nil && *op.Base == "" {
				return nil, fmt.Errorf("gitrepo: remove %s: base must be the version that was read", op.Path)
			}
			op.Path, err = claim(op.Path)
		case OpRename:
			if op.From, err = claim(op.From); err == nil {
				op.To, err = claim(op.To)
			}
		default:
			return nil, fmt.Errorf("gitrepo: unknown op %q", op.Op)
		}
		if err != nil {
			return nil, err
		}
		if op.Base != nil && *op.Base != "" && !isVersion(*op.Base) {
			return nil, fmt.Errorf("gitrepo: invalid base %q", *op.Base)
		}
		out = append(out, op)
	}
	return out, nil
}

// cleanRepoPath turns a client path into a clean repo-relative path with
// forward slashes.
//
// **On error:** an empty path, the repo root, a ".." component (it would
// escape the worktree), or anything under .git.
func cleanRepoPath(p string) (string, error) {
	for _, part := range strings.Split(p, "/") {
		if part == ".." {
			return "", fmt.Errorf("gitrepo: path %q escapes the worktree", p)
		}
	}
	c := strings.TrimPrefix(path.Clean("/"+p), "/")
	if c == "" {
		return "", fmt.Errorf("gitrepo: path %q names the repository root", p)
	}
	first, _, _ := strings.Cut(c, "/")
	if strings.EqualFold(first, ".git") {
		return "", fmt.Errorf("gitrepo: path %q is inside .git", p)
	}
	return c, nil
}

// opPaths lists every path an op reads or writes: the paths one ls-tree call
// checks before the commit, and the paths whose version the answer reports.
func opPaths(ops []CommitOp) []string {
	var out []string
	for _, op := range ops {
		if op.Op == OpRename {
			out = append(out, op.From, op.To)
		} else {
			out = append(out, op.Path)
		}
	}
	return out
}

// checkExistence refuses ops whose target is missing (a remove or a rename
// source with no base) or occupied (a rename destination), before anything
// is written. Ops with a Base were settled by the stale check.
func checkExistence(ops []CommitOp, tree map[string]treeEntry) error {
	for _, op := range ops {
		switch op.Op {
		case OpRemove:
			if _, ok := tree[op.Path]; !ok {
				return fmt.Errorf("gitrepo: remove %s: no such file or folder", op.Path)
			}
		case OpRename:
			if tree[op.From].typ != "blob" {
				return fmt.Errorf("gitrepo: rename %s: no such file", op.From)
			}
			if _, ok := tree[op.To]; ok {
				return fmt.Errorf("gitrepo: rename to %s: it already exists", op.To)
			}
		}
	}
	return nil
}

// lsPaths returns the tree entries of paths at commit, read in dir (any
// checkout sharing the object store). An absent path has no entry. Pathspecs
// are literal, so a file named "*.md" matches only itself.
func lsPaths(dir, commit string, paths []string) (map[string]treeEntry, error) {
	out := map[string]treeEntry{}
	if len(paths) == 0 {
		return out, nil
	}
	args := append([]string{"--literal-pathspecs", "ls-tree", "-z", "--full-tree", commit, "--"}, paths...)
	raw, err := run(dir, args...)
	if err != nil {
		return nil, err
	}
	for _, rec := range strings.Split(raw, "\x00") {
		meta, p, ok := strings.Cut(rec, "\t")
		if !ok {
			continue
		}
		f := strings.Fields(meta)
		if len(f) != 3 {
			continue
		}
		out[p] = treeEntry{typ: f[1], obj: f[2]}
	}
	return out, nil
}

// ensureParent creates full's parent folders, refusing a parent that a
// symbolic link inside the repo resolves to somewhere outside root.
func ensureParent(root, full string) error {
	parent := filepath.Dir(full)
	existing := parent
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		next := filepath.Dir(existing)
		if next == existing {
			break
		}
		existing = next
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	realExisting, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return err
	}
	if realExisting != realRoot && !strings.HasPrefix(realExisting, realRoot+string(filepath.Separator)) {
		return fmt.Errorf("gitrepo: path %q leaves the worktree through a link", strings.TrimPrefix(full, root))
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("gitrepo: mkdir: %w", err)
	}
	return nil
}

// resolveFromLocked returns the commit a new draft starts from: the local
// trunk head when from is "", else from itself once it is known to be on
// trunk (local or origin's). The caller holds r.mu.
//
// **On error:** from is not a full commit id, or not on trunk.
func (r *Repo) resolveFromLocked(from string) (string, error) {
	trunk := "refs/heads/" + r.defaultBranch
	if from == "" {
		out, err := run(r.mainDir, "rev-parse", trunk)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(out), nil
	}
	if !isVersion(from) {
		return "", fmt.Errorf("gitrepo: from %q is not a commit id", from)
	}
	if _, err := run(r.mainDir, "cat-file", "-e", from+"^{commit}"); err != nil {
		return "", fmt.Errorf("gitrepo: from %s is not a known commit", from)
	}
	for _, ref := range []string{trunk, "refs/remotes/origin/" + r.defaultBranch} {
		if _, err := run(r.mainDir, "merge-base", "--is-ancestor", from, ref); err == nil {
			return from, nil
		}
	}
	return "", fmt.Errorf("gitrepo: from %s is not on %s", from, r.defaultBranch)
}

// plainDraftID reports whether id is one path segment that names an entry of
// the worktree folder, and so cannot lead out of it.
func plainDraftID(id string) bool {
	return id != "" && id != "." && id != ".." && !strings.ContainsAny(id, "/\\\x00")
}

// draftDirLocked resolves an existing draft id to its worktree directory.
//
// **On error:** the id is not a plain name (it could otherwise reach the
// main checkout, as "../main" would), or the draft has no worktree.
func (r *Repo) draftDirLocked(id string) (string, error) {
	if !plainDraftID(id) {
		return "", fmt.Errorf("gitrepo: unknown worktree %q", id)
	}
	dir := filepath.Join(r.worktreeRoot, id)
	if _, err := os.Stat(dir); err != nil {
		return "", fmt.Errorf("gitrepo: unknown worktree %q", id)
	}
	return dir, nil
}

// restoreCleanLocked puts a draft worktree back at its HEAD if a crashed
// call left uncommitted changes there (see Commit's invariant).
func restoreCleanLocked(dir string) error {
	st, err := run(dir, "status", "--porcelain")
	if err != nil {
		return err
	}
	_, merging := run(dir, "rev-parse", "-q", "--verify", "MERGE_HEAD")
	if strings.TrimSpace(st) == "" && merging != nil {
		return nil
	}
	if _, err := run(dir, "reset", "-q", "--hard", "HEAD"); err != nil {
		return err
	}
	_, err = run(dir, "clean", "-q", "-f", "-d")
	return err
}

// dropDraftLocked deletes a draft created by the failing call: its worktree,
// its directory and its local branch. Origin never got it (a confirmed push
// is never rolled back), so there is nothing to delete there.
func (r *Repo) dropDraftLocked(dir, branch string) {
	_, _ = run(r.mainDir, "worktree", "remove", "--force", dir)
	_ = os.RemoveAll(dir)
	_, _ = run(r.mainDir, "worktree", "prune")
	_, _ = run(r.mainDir, "branch", "-D", branch)
}

// originHeadLocked asks origin where branch points now ("" if it has no such
// branch). Commit uses it to tell a rejected push from one that landed but
// reported a failure.
func (r *Repo) originHeadLocked(branch string) (string, error) {
	out, err := run(r.mainDir, "ls-remote", "origin", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	sha, _, _ := strings.Cut(strings.TrimSpace(out), "\t")
	return sha, nil
}
