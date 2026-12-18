// Package backend defines the ContentSource interface that the wiki plugin uses
// to read and write markdown files, and to manage draft/publish lifecycles.
//
// **invariant:** none — see individual exported symbols.
package backend

import (
	"context"
	"crypto/sha1" //nolint:gosec // a git blob id is a SHA-1 by definition, not a security hash
	"encoding/hex"
	"errors"
	"strconv"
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

	// Publishing is not here: it is GitContentSource.Publish, which the
	// wiki's publish gate calls with the commits it validated.

	// DiscardDraft deletes the draft branch without merging.
	DiscardDraft(ctx context.Context, draftID string) error

	// Head returns the commit this source's worktree is at now.
	Head(ctx context.Context) (string, error)

	// ReadVersion returns the bytes of the file version v (a blob id, see
	// BlobVersion), whatever worktree or path it was read from. It is how a
	// client gets the base of a three-way merge.
	ReadVersion(ctx context.Context, version string) ([]byte, error)

	// Commit applies several writes and removes as one atomic commit and one
	// push. Stale bases, a moved head and refused drafts are answers in the
	// result's Status, not errors. Backends without drafts return
	// ErrNotSupported.
	Commit(ctx context.Context, req CommitRequest) (CommitResult, error)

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

// Commit op kinds.
const (
	OpWrite  = "write"
	OpRemove = "remove"
)

// Commit statuses (the git plugin's git.commit statuses the wiki handles).
const (
	StatusCommitted = "committed"
	StatusStale     = "stale"
	StatusMoved     = "moved"
	// StatusConflict and StatusTrunkMoved answer a commit with MergeTrunk only:
	// files both sides changed that git cannot merge, and a commit that is not
	// on trunk. Nothing was written.
	StatusConflict   = "conflict"
	StatusTrunkMoved = "trunk_moved"
)

// CommitOp is one change in a Commit.
type CommitOp struct {
	Op      string // OpWrite or OpRemove
	Path    string // repo-relative, forward slashes
	Content []byte // a write's bytes
	// Base is the version the caller read ("" = the file must not exist);
	// nil means "don't check".
	Base *string
}

// CommitRequest is the input to ContentSource.Commit.
type CommitRequest struct {
	// Worktree is the draft to commit to; "" starts a new draft.
	Worktree string
	// From (new draft only) branches off exactly this trunk commit.
	From string
	// ExpectHead (existing draft only) refuses with StatusMoved unless the
	// draft's HEAD is this commit.
	ExpectHead string
	// DraftName (new draft only) names the draft instead of the message.
	DraftName string
	Message   string
	Ops       []CommitOp
	// AllowEmpty (new draft only) permits no Ops: the draft gets one empty
	// commit, so it has a creator and created time before anything is saved.
	AllowEmpty bool
	// MergeTrunk (existing draft only) makes the commit a merge of the draft
	// and this trunk commit. Ops may then be empty.
	MergeTrunk string
}

// StaleFile is one op whose Base no longer matches.
type StaleFile struct {
	Path    string `json:"path"`
	Base    string `json:"base"`
	Current string `json:"current"`
}

// CommitResult is Commit's answer; Status says which fields are set.
type CommitResult struct {
	Status   string            `json:"status"`
	Worktree string            `json:"worktree"`
	Branch   string            `json:"branch"`
	Commit   string            `json:"commit"`
	Created  bool              `json:"created"`
	Pushed   bool              `json:"pushed"`
	Versions map[string]string `json:"versions"`
	Head     string            `json:"head"`
	Stale    []StaleFile       `json:"stale"`
	// Trunk and Files describe a StatusConflict; Trunk also StatusTrunkMoved.
	Trunk string         `json:"trunk"`
	Files []ConflictFile `json:"files"`
}

// BlobVersion is the version of a file's exact bytes: the git blob id,
// sha1("blob <len>\0" + bytes) in hex, which is what `git hash-object`
// prints. Two files with equal bytes have equal versions.
func BlobVersion(b []byte) string {
	h := sha1.New() //nolint:gosec // see import
	h.Write([]byte("blob " + strconv.Itoa(len(b)) + "\x00"))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

// Publish statuses (git.publish's answers).
const (
	PublishPublished  = "published"
	PublishMoved      = "moved"
	PublishTrunkMoved = "trunk_moved"
	PublishConflict   = "conflict"
)

// PublishRequest is the input to GitContentSource.Publish.
type PublishRequest struct {
	// Draft is the draft to publish.
	Draft string
	// ExpectHead is the draft commit the caller validated; required.
	ExpectHead string
	// ExpectTrunk is the trunk commit the caller validated against; "" skips
	// the check.
	ExpectTrunk string
	// Message is the merge commit's message; "" lets the git plugin choose.
	Message string
	// KeepDraft leaves the draft and its details in place after a landed
	// publish, for a caller with something to finish first.
	KeepDraft bool
}

// ConflictFile is one conflicted path of a publish, with the three versions
// a client merges: the merge base's, the draft's and trunk's ("" when that
// side lacks the file). Each is readable with ReadVersion.
type ConflictFile struct {
	Path         string `json:"path"`
	BaseVersion  string `json:"base_version"`
	DraftVersion string `json:"draft_version"`
	TrunkVersion string `json:"trunk_version"`
}

// PublishResult is git.publish's answer; Status says which fields are set.
type PublishResult struct {
	Status      string         `json:"status"`
	Commit      string         `json:"commit"`
	TrunkBefore string         `json:"trunk_before"`
	TrunkAfter  string         `json:"trunk_after"`
	Head        string         `json:"head"`
	Trunk       string         `json:"trunk"`
	Files       []ConflictFile `json:"files"`
}

// Change is one file a draft changed since its merge base with trunk.
type Change struct {
	Path string `json:"path"`
	// Status is "A", "M" or "D".
	Status string `json:"status"`
	// Version is the file's version at the draft's head ("" for a D) and
	// OldVersion its version at the merge base ("" for an A).
	Version    string `json:"version"`
	OldVersion string `json:"old_version"`
}

// Changes is a draft's own changes: what it would bring to trunk.
type Changes struct {
	// Head is the draft's commit, Trunk the local trunk commit and Base their
	// merge base, all read together under the git plugin's lock. Base equals
	// Trunk when the draft holds everything published, and Head when everything
	// in the draft is published.
	Head  string   `json:"head"`
	Trunk string   `json:"trunk"`
	Base  string   `json:"base"`
	Files []Change `json:"files"`
}

// DraftDetails is the part of a draft's details (its draft.json) the wiki
// reads. Creator is "" when the draft has no details.
type DraftDetails struct {
	Creator  string `json:"creator"`
	Created  string `json:"created"`
	Assignee string `json:"assignee"`
	Name     string `json:"name"`
}

// DraftRow is one draft of git.drafts.list: its commit, when it last changed,
// whether origin has it, and its parsed draft.json.
type DraftRow struct {
	ID string `json:"id"`
	// Head is the draft's commit; Updated its committer date (RFC 3339).
	Head    string `json:"head"`
	Updated string `json:"updated"`
	// Ahead counts the draft's own commits; Pushed is false while the local
	// branch differs from origin's.
	Ahead  int  `json:"ahead"`
	Pushed bool `json:"pushed"`
	// MetaVersion is the details branch's commit ("" when there is none).
	MetaVersion string `json:"meta_version"`
	// Details is the draft's draft.json; the zero value when it has none.
	Details DraftDetails `json:"details"`
}

// Details-branch op kinds (git.drafts.meta.write).
const (
	MetaPut    = "put"
	MetaAppend = "append"
	MetaDelete = "delete"
)

// MetaOp is one change to a draft's details files. Content is a put's bytes
// or an append's addition.
type MetaOp struct {
	Op      string
	Name    string
	Content []byte
}

// MetaState is a draft's details files as last committed. Version is the
// details branch's commit, "" when the draft has none.
type MetaState struct {
	Version string
	Files   map[string][]byte
}

// Details-write statuses.
const (
	MetaWritten = "written"
	MetaStale   = "stale"
)

// MetaWriteResult is git.drafts.meta.write's answer: MetaWritten, or MetaStale
// with Version the branch's actual commit (nothing was written).
type MetaWriteResult struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}
