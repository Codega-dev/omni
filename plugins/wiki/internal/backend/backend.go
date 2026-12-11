// Package backend defines the ContentSource interface that the wiki plugin uses
// to read and write markdown files, and to manage draft/publish lifecycles.
//
// **invariant:** none — see individual exported symbols.
package backend

import (
	"context"
	"errors"
	"time"
)

// ErrNotSupported is returned by methods that the backend does not implement
// (e.g. write and draft operations on the read-only git backend).
var ErrNotSupported = errors.New("backend: operation not supported")

// FileMeta describes a single file returned by List.
type FileMeta struct {
	Path    string
	ModTime time.Time
	// Version is an opaque token that changes iff the file's content changes,
	// obtainable without downloading the bytes (the omni file id on the server
	// backend, which is immutable per uploaded version). Empty when the backend
	// reports none — callers must then always re-read. Lets reload skip the
	// download for files whose version is unchanged since the last List.
	Version string
}

// Draft is a named, in-progress set of edits that can be published or
// discarded. On the git backend, drafts map to worktrees / branches.
type Draft struct {
	ID    string   // branch name (git backend) or other backend-specific key
	Name  string   // human-readable label
	Pages []string // slugs of pages touched on this draft
}

// ContentSource abstracts over a versioned file store.
//
// Read operations (List + Read) are used in the initial implementation.
// Write and draft operations are defined now for interface stability; a
// backend that does not support them should return ErrNotSupported.
//
// **invariant:** List returns only .md files; callers may assume all
// paths end with ".md".
type ContentSource interface {
	// List enumerates all .md files reachable from the root of this source.
	List(ctx context.Context) ([]FileMeta, error)

	// Read returns the raw bytes of the file at path (as returned by List).
	Read(ctx context.Context, path string) ([]byte, error)

	// Write creates or overwrites path with content, committing with message.
	// worktree selects the draft to write into ("" = the default branch,
	// which forks a new draft on first write). It returns the worktree id
	// the content landed in — possibly newly forked — so the caller rides
	// it for subsequent writes to the same draft.
	Write(ctx context.Context, worktree, path string, content []byte, message string) (string, error)

	// Delete removes path from the source.
	Delete(ctx context.Context, path string) error

	// Draft lifecycle — on the git backend these map to branch operations.

	// ListDrafts returns all open drafts visible to the caller.
	ListDrafts(ctx context.Context) ([]Draft, error)

	// CreateDraft opens a new draft (branch) with the given human name.
	CreateDraft(ctx context.Context, name string) (Draft, error)

	// PublishDraft merges the draft into the default branch and closes it.
	PublishDraft(ctx context.Context, draftID string) error

	// DiscardDraft deletes the draft branch without merging.
	DiscardDraft(ctx context.Context, draftID string) error

	// History returns a path's commits with per-commit diffs, newest
	// first. worktree scopes the read to a draft; limit caps the entries.
	History(ctx context.Context, worktree, path string, limit int) ([]HistoryEntry, error)
}

// HistoryEntry is one commit with its diff.
type HistoryEntry struct {
	Sha     string
	Date    string
	Message string
	Diff    string
}
