package gitrepo

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// applyOps performs ops in the worktree at dir and stages them. It runs under
// the repository lock, so the git processes it starts must not grow with the
// ops: a run of ops whose order cannot matter is staged by one `git rm` and
// one `git add`. A new run starts only where an op depends on an earlier one
// (see runLen).
//
// **Ensures:** the index, and any error, are what performing and staging the
// ops one at a time gives. With several ops at fault the error is the first
// one's.
// **On error:** the ops are part done and the caller rolls the worktree back.
// Files this call created are already gone, because `git clean` would leave
// the ignored ones.
func applyOps(dir string, ops []CommitOp) error {
	var created []string
	for len(ops) > 0 {
		n := runLen(ops)
		made, err := applyRun(dir, ops[:n])
		created = append(created, made...)
		if err != nil {
			removeCreated(dir, created)
			return err
		}
		ops = ops[n:]
	}
	return nil
}

// runLen is how many of the leading ops can be staged together, at least one:
// the removes first, then the writes. An op starts a new run when it
//   - touches a path an earlier op of the run touches, or a folder of one, or
//     something inside one; except a write after a remove, which is the order
//     a run has anyway;
//   - changes the ignore rules or attributes of a file written earlier in the
//     run, which git must read as they were;
//   - is a rename, or touches .gitmodules, which `git rm` edits.
func runLen(ops []CommitOp) int {
	written, removed := newPathSet(), newPathSet()
	for i, op := range ops {
		// Folded, so that names a case-insensitive disk holds as one file
		// count as one here.
		p := strings.ToLower(op.Path)
		alone := (op.Op != OpWrite && op.Op != OpRemove) || p == ".gitmodules"
		if alone {
			return max(i, 1)
		}
		base := path.Base(p)
		rules := base == ".gitignore" || base == ".gitattributes"
		if written.touches(p) || (op.Op == OpRemove && removed.touches(p)) ||
			(rules && written.folders[path.Dir(p)]) {
			return i
		}
		if op.Op == OpWrite {
			written.add(p)
		} else {
			removed.add(p)
		}
	}
	return len(ops)
}

// pathSet is a set of clean relative paths and of every folder above them
// ("." is the root).
type pathSet struct{ paths, folders map[string]bool }

func newPathSet() pathSet { return pathSet{map[string]bool{}, map[string]bool{}} }

func (s pathSet) add(p string) {
	s.paths[p] = true
	for d := path.Dir(p); !s.folders[d]; d = path.Dir(d) {
		s.folders[d] = true
	}
}

// touches reports whether p is in the set, above a path in it or below one.
func (s pathSet) touches(p string) bool {
	if s.paths[p] || s.folders[p] {
		return true
	}
	for d := path.Dir(p); d != "."; d = path.Dir(d) {
		if s.paths[d] {
			return true
		}
	}
	return false
}

// applyRun performs and stages one run of ops (see runLen). created lists the
// files it wrote that did not exist before, on an error too.
func applyRun(dir string, ops []CommitOp) (created []string, err error) {
	if op := ops[0]; op.Op == OpRename {
		return nil, applyRename(dir, op)
	}
	var removes []string
	var removeAt []int // removes[i] is ops[removeAt[i]]
	for i, op := range ops {
		if op.Op == OpRemove {
			removes = append(removes, op.Path)
			removeAt = append(removeAt, i)
		}
	}
	failed, removeErr := runPaths(dir, removes, "rm", "-r", "-q")
	if removeErr != nil {
		// A write before the refused remove may be at fault too, and then
		// the error is that one's.
		ops = ops[:removeAt[failed]]
	}
	var written []string
	var writeErr error
	for _, op := range ops {
		if op.Op == OpRemove {
			continue
		}
		var isNew bool
		if isNew, writeErr = writeFile(dir, op); isNew {
			created = append(created, op.Path)
		}
		if writeErr != nil {
			break
		}
		written = append(written, op.Path)
	}
	if _, err := runPaths(dir, written, "add"); err != nil {
		return created, err
	}
	if writeErr != nil {
		return created, writeErr
	}
	return created, removeErr
}

// runPaths runs `git <args> -- <paths>` in dir, with every path taken
// literally. The paths go on stdin, so no number of them exceeds the system's
// argument limit.
//
// **On error:** the error is the one git gives for the first path it refuses,
// on its own, and failed is that path's index. git names the paths of a
// refused batch in no set way, so the batch is halved until one path is left.
func runPaths(dir string, paths []string, args ...string) (failed int, err error) {
	full := append([]string{"--literal-pathspecs"}, args...)
	switch len(paths) {
	case 0:
		return 0, nil
	case 1:
		_, err := run(dir, append(full, "--", paths[0])...)
		return 0, err
	}
	full = append(full, "--pathspec-from-file=-", "--pathspec-file-nul")
	if _, err := runInput(dir, strings.Join(paths, "\x00"), full...); err == nil || errors.Is(err, errTooLong) {
		return 0, err
	}
	mid := len(paths) / 2
	if failed, err := runPaths(dir, paths[:mid], args...); err != nil {
		return failed, err
	}
	failed, err = runPaths(dir, paths[mid:], args...)
	return mid + failed, err
}

// writeFile puts a write op's content in the worktree at dir, without staging
// it. created reports whether the file is new, on an error too.
func writeFile(dir string, op CommitOp) (created bool, err error) {
	full, err := safeJoin(dir, op.Path)
	if err != nil {
		return false, err
	}
	if err := ensureParent(dir, full); err != nil {
		return false, err
	}
	fi, err := os.Lstat(full)
	created = os.IsNotExist(err)
	if err == nil {
		if fi.IsDir() {
			return false, fmt.Errorf("gitrepo: write %s: it is a folder", op.Path)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			// Replace the link itself; never write through it.
			if err := os.Remove(full); err != nil {
				return false, fmt.Errorf("gitrepo: write %s: %w", op.Path, err)
			}
		}
	}
	if err := os.WriteFile(full, op.Content, 0o644); err != nil {
		return created, fmt.Errorf("gitrepo: write %s: %w", op.Path, err)
	}
	return created, nil
}

// removeCreated deletes files applyOps created in the worktree at dir, and the
// folders that leaves empty.
func removeCreated(dir string, created []string) {
	for _, p := range created {
		_ = os.Remove(filepath.Join(dir, p))
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			full := filepath.Join(dir, d)
			if fi, err := os.Lstat(full); err != nil || !fi.IsDir() || os.Remove(full) != nil {
				break
			}
		}
	}
}

// applyRename performs a rename op in the worktree at dir and stages it.
func applyRename(dir string, op CommitOp) error {
	to, err := safeJoin(dir, op.To)
	if err != nil {
		return err
	}
	if err := ensureParent(dir, to); err != nil {
		return err
	}
	_, err = run(dir, "mv", "--", op.From, op.To)
	return err
}
