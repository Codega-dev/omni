package backend

import (
	"context"
	"fmt"
	"time"
)

// ChangedAll implements Times with one git.times.
func (g *GitContentSource) ChangedAll(ctx context.Context, worktree string) (map[string]time.Time, error) {
	var res struct {
		Files map[string]string `json:"files"`
	}
	if err := g.call(ctx, "git.times", map[string]any{"worktree": worktree}, &res); err != nil {
		return nil, err
	}
	out := make(map[string]time.Time, len(res.Files))
	for file, date := range res.Files {
		at, err := time.Parse(time.RFC3339, date)
		if err != nil {
			return nil, fmt.Errorf("wiki: git.times: %s: %w", file, err)
		}
		out[file] = at
	}
	return out, nil
}

// VersionAt implements Times with one git.log. It looks back 100 commits of the file.
func (g *GitContentSource) VersionAt(ctx context.Context, worktree, path string, at time.Time) (string, error) {
	logged, err := g.log(ctx, worktree, path, 100)
	if err != nil {
		return "", err
	}
	for _, c := range logged {
		made, err := time.Parse(time.RFC3339, c.Date)
		if err != nil {
			return "", fmt.Errorf("wiki: git.log: %s: %w", path, err)
		}
		if !made.After(at) {
			return c.Version, nil
		}
	}
	return "", nil
}

func (f folderStore) ChangedAll(ctx context.Context, worktree string) (map[string]time.Time, error) {
	t, err := part[Times](f, CapTimes)
	if err != nil {
		return nil, err
	}
	all, err := t.ChangedAll(ctx, worktree)
	out := make(map[string]time.Time, len(all))
	for file, at := range all {
		if p, ok := f.wiki(file); ok {
			out[p] = at
		}
	}
	return out, err
}

func (f folderStore) VersionAt(ctx context.Context, worktree, p string, at time.Time) (string, error) {
	t, err := part[Times](f, CapTimes)
	if err != nil {
		return "", err
	}
	file, err := f.repo(p)
	if err != nil {
		return "", err
	}
	return t.VersionAt(ctx, worktree, file, at)
}
