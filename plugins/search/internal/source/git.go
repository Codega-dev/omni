package source

import (
	"context"
	"encoding/base64"
	"fmt"
	"path"
	"strings"
	"time"
)

// GitChangedEvent is the ephemeral event the git plugin publishes when a pull
// advances its default branch. Cross-plugin wire contract — keep in sync with
// the git plugin's publisher and the wiki plugin's subscriber.
const GitChangedEvent = "git.changed"

// GitDriver indexes a repository served by the git plugin, reaching it through
// the omni server's reverse-RPC proxy rather than cloning a second copy. One
// clone on the box, one deploy key, one pull loop — the plugin already owns
// all three.
//
// Location keys:
//
//	handler  — git plugin handler prefix (default "git"); set this when
//	           several git plugins run under namespaced handlers
//	worktree — git worktree name; empty = default branch
//	subpath  — repository subdirectory to serve as the source root, e.g.
//	           "docs/kb"; empty = repository root
//
// **invariant:** every Item.ID is relative to subpath, so a source rooted at
// docs/kb yields "widgets/inputs/button.md", not "docs/kb/widgets/…".
type GitDriver struct {
	spec     Spec
	call     PluginCaller
	handler  string
	worktree string
	subpath  string
}

// NewGitDriver builds a git driver that calls the git plugin via call.
func NewGitDriver(s Spec, call PluginCaller) *GitDriver {
	handler := s.Location["handler"]
	if handler == "" {
		handler = "git"
	}
	return &GitDriver{
		spec:     s,
		call:     call,
		handler:  handler,
		worktree: s.Location["worktree"],
		subpath:  strings.Trim(s.Location["subpath"], "/"),
	}
}

// WatchEvents makes this driver event-driven: the git plugin already announces
// every pull that advances the branch, so no interval sweep is needed to stay
// current.
func (d *GitDriver) WatchEvents() []string { return []string{GitChangedEvent} }

// List walks the repository through git.readdir.
func (d *GitDriver) List(ctx context.Context) ([]Item, error) {
	return d.listDir(ctx, "")
}

func (d *GitDriver) listDir(ctx context.Context, rel string) ([]Item, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var resp struct {
		Entries []struct {
			Name     string    `json:"name"`
			IsDir    bool      `json:"isDir"`
			Modified time.Time `json:"modified"`
		} `json:"entries"`
	}
	if err := d.call(ctx, d.handler+".readdir", map[string]any{
		"worktree": d.worktree,
		"path":     d.repoPath(rel),
	}, &resp); err != nil {
		return nil, fmt.Errorf("source %q: readdir %q: %w", d.spec.ID, rel, err)
	}

	var out []Item
	for _, e := range resp.Entries {
		child := e.Name
		if rel != "" {
			child = rel + "/" + e.Name
		}
		if d.spec.SkipSegment(e.Name) {
			continue
		}
		if e.IsDir {
			sub, err := d.listDir(ctx, child)
			if err != nil {
				return nil, err
			}
			out = append(out, sub...)
			continue
		}
		sourceType, ok := d.spec.Accepts(child)
		if !ok {
			continue
		}
		out = append(out, Item{
			ID:      child,
			Version: gitVersion(e.Modified),
			Type:    sourceType,
			ModTime: e.Modified,
		})
	}
	return out, nil
}

// Read fetches one file through git.read.
func (d *GitDriver) Read(ctx context.Context, id string) ([]byte, error) {
	var resp struct {
		ContentB64 string `json:"content_b64"`
	}
	if err := d.call(ctx, d.handler+".read", map[string]any{
		"worktree": d.worktree,
		"path":     d.repoPath(id),
	}, &resp); err != nil {
		return nil, fmt.Errorf("source %q: read %q: %w", d.spec.ID, id, err)
	}
	data, err := base64.StdEncoding.DecodeString(resp.ContentB64)
	if err != nil {
		return nil, fmt.Errorf("source %q: decode %q: %w", d.spec.ID, id, err)
	}
	return data, nil
}

// repoPath re-attaches the configured subpath to a source-relative path.
func (d *GitDriver) repoPath(rel string) string {
	if d.subpath == "" {
		return rel
	}
	if rel == "" {
		return d.subpath
	}
	return path.Join(d.subpath, rel)
}

// gitVersion turns the worktree mtime the git plugin reports into a change
// token. A zero time yields "", which the syncer treats as "always re-read"
// rather than trusting a bogus token.
func gitVersion(mod time.Time) string {
	if mod.IsZero() {
		return ""
	}
	return mod.UTC().Format(time.RFC3339Nano)
}
