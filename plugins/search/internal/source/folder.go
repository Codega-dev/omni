package source

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// FolderDriver indexes a directory tree on the machine running the plugin.
//
// Location keys:
//
//	path — absolute path to the root directory (required)
//
// This driver only works when the search plugin can see the directory itself.
// That is the one constraint the pull model carries that a push producer does
// not, and it is why a remote checkout wants the git driver instead.
//
// **invariant:** every Item.ID is a slash-separated path relative to root, and
// root+ID never escapes root.
type FolderDriver struct {
	spec Spec
	root string
}

// NewFolderDriver builds a folder driver from a validated spec.
func NewFolderDriver(s Spec) *FolderDriver {
	return &FolderDriver{spec: s, root: filepath.Clean(s.Location["path"])}
}

// List walks the tree, pruning excluded directories before descending so a
// node_modules is never entered rather than entered and discarded file by file.
func (d *FolderDriver) List(ctx context.Context) ([]Item, error) {
	var out []Item
	err := filepath.WalkDir(d.root, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			// An unreadable subtree shouldn't abort the whole sweep.
			if entry != nil && entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entry.IsDir() {
			if p != d.root && d.spec.SkipSegment(entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(d.root, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		sourceType, ok := d.spec.Accepts(rel)
		if !ok {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		out = append(out, Item{
			ID:      rel,
			Version: fileVersion(info.ModTime().UnixNano(), info.Size()),
			Type:    sourceType,
			ModTime: info.ModTime(),
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("source %q: walk %s: %w", d.spec.ID, d.root, err)
	}
	return out, nil
}

// Read returns the file's bytes, refusing any id that escapes the root.
func (d *FolderDriver) Read(_ context.Context, id string) ([]byte, error) {
	full, err := d.resolve(id)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(full)
}

// resolve joins id onto the root and verifies the result stays inside it, so a
// stored "../../etc/passwd" from a hand-edited source row can't read outside.
func (d *FolderDriver) resolve(id string) (string, error) {
	full := filepath.Clean(filepath.Join(d.root, filepath.FromSlash(id)))
	rel, err := filepath.Rel(d.root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("source %q: path %q escapes the source root", d.spec.ID, id)
	}
	return full, nil
}

// fileVersion combines mtime and size into a change token. Either alone misses
// a real edit: same-second rewrites keep the mtime, and many edits keep the size.
func fileVersion(modNanos, size int64) string {
	return strconv.FormatInt(modNanos, 36) + "-" + strconv.FormatInt(size, 36)
}
