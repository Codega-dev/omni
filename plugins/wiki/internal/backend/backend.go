// Package backend defines the stores the wiki plugin reads and writes markdown
// files through: Store, and one interface per optional capability.
//
// **invariant:** none — see individual exported symbols.
package backend

import (
	"context"
	"crypto/sha1" //nolint:gosec // a git blob id is a SHA-1 by definition, not a security hash
	"encoding/hex"
	"slices"
	"strconv"
	"time"
)

// FileMeta describes a single file returned by List.
type FileMeta struct {
	Path    string
	ModTime time.Time
	// Version is an opaque token for the file's content, obtainable without
	// downloading the bytes (the omni file id on the server backend, which is
	// immutable per uploaded version). It changes iff the content changes, and
	// two files with one version have the same bytes. Empty when the backend
	// reports none — callers must then always re-read. Lets a page set reuse
	// what is already loaded.
	Version string
}

// Draft is a named, in-progress set of edits that can be published or
// discarded. On the git backend, drafts map to worktrees / branches.
type Draft struct {
	ID    string   // branch name (git backend) or other backend-specific key
	Name  string   // human-readable label
	Pages []string // slugs of pages touched on this draft
}

// Capability names one optional part of a store. A store declares the ones it
// has, and a caller reaches the matching interface only through As.
type Capability string

// The capabilities, each with the interface it stands for.
const (
	CapReader     Capability = "reader"      // Reader
	CapVersions   Capability = "versions"    // Versions
	CapCommit     Capability = "commit"      // Committer
	CapDrafts     Capability = "drafts"      // Drafter
	CapPublish    Capability = "publish"     // Publisher
	CapDraftFiles Capability = "draft_files" // DraftFiles
	CapBlobs      Capability = "blobs"       // Blobs
	CapTimes      Capability = "times"       // Times
)

// Store is a file store the wiki reads pages from, plus the list of what else
// it can do.
//
// **invariant:** Capabilities includes CapReader, never changes over a store's
// life, and names a capability only if the store implements its interface
// (TestStoresImplementWhatTheyDeclare).
type Store interface {
	Reader
	// Capabilities lists what the store can do.
	Capabilities() []Capability
}

// As returns s as T only when s declares c and implements T. A nil s has no
// capability.
func As[T any](s Store, c Capability) (T, bool) {
	var none T
	if s == nil || !slices.Contains(s.Capabilities(), c) {
		return none, false
	}
	t, ok := s.(T)
	return t, ok
}

// Reader lists and reads the current files. Every store is one.
//
// **invariant:** List returns only .md files; callers may assume all
// paths end with ".md".
type Reader interface {
	// List enumerates all .md files reachable from the root of this source.
	List(ctx context.Context) ([]FileMeta, error)

	// Read returns the raw bytes of the file at path (as returned by List).
	Read(ctx context.Context, path string) ([]byte, error)
}

// Versions reads a store that keeps commits.
type Versions interface {
	// Head returns the commit this source's worktree is at now.
	Head(ctx context.Context) (string, error)

	// ReadVersion returns the bytes of the file version v (a blob id, see
	// BlobVersion), whatever worktree or path it was read from. It is how a
	// client gets the base of a three-way merge.
	ReadVersion(ctx context.Context, version string) ([]byte, error)

	// History returns the versions a path has had, newest first, with their
	// diffs: a published draft is one, however many saves it had. worktree scopes
	// the read to a draft; limit caps the entries, at most 100, and when the last
	// one has a Before there are older ones.
	History(ctx context.Context, worktree, path string, limit int) ([]HistoryEntry, error)

	// Changed is when the file at path last changed in worktree: the time of its
	// latest commit, zero for a file no commit has.
	Changed(ctx context.Context, worktree, path string) (time.Time, error)
}

// Times knows of all files at once what Versions.Changed knows of one.
type Times interface {
	// ChangedAll is when each file of worktree last changed, by path. Files deleted
	// since may be in it.
	ChangedAll(ctx context.Context, worktree string) (map[string]time.Time, error)

	// VersionAt is the version the file at path had at a time: the one its newest
	// commit up to then left, "" where there is none.
	VersionAt(ctx context.Context, worktree, path string, at time.Time) (string, error)
}

// Committer writes to a store.
type Committer interface {
	// Commit applies several writes and removes as one atomic commit and one
	// push. Stale bases, a moved head and refused drafts are answers in the
	// result's Status, not errors.
	Commit(ctx context.Context, req CommitRequest) (CommitResult, error)
}

// Drafter is the lifecycle of drafts, on the git backend branches.
type Drafter interface {
	// Drafts lists every draft with its details.
	Drafts(ctx context.Context) ([]DraftRow, error)

	// CreateDraft opens a new draft (branch) with the given human name.
	CreateDraft(ctx context.Context, name string) (Draft, error)

	// DiscardDraft deletes the draft branch without merging.
	DiscardDraft(ctx context.Context, draftID string) error

	// Changes lists a draft's own changes since its merge base with trunk.
	Changes(ctx context.Context, draft string) (Changes, error)
}

// Publisher lands drafts on trunk.
type Publisher interface {
	// Publish lands the draft, only at the commits the caller validated.
	Publish(ctx context.Context, req PublishRequest) (PublishResult, error)
}

// DraftFiles is what a draft carries beside its pages and never publishes: its
// details, comments and records.
type DraftFiles interface {
	// ReadMeta reads the files of a draft's details that pick names.
	ReadMeta(ctx context.Context, draft string, pick MetaPick) (MetaState, error)

	// WriteMeta applies ops to a draft's details; with base set, only if they
	// are still at that version.
	WriteMeta(ctx context.Context, draft string, base *string, ops []MetaOp) (MetaWriteResult, error)

	// DraftDetails is the draft's draft.json.
	DraftDetails(ctx context.Context, draft string) (DraftDetails, error)
}

// Blobs reaches every file of a store, images and other assets included.
type Blobs interface {
	// Assets lists the files that are not pages.
	Assets(ctx context.Context) ([]FileMeta, error)

	// Listing lists pages and assets at one commit.
	Listing(ctx context.Context) (Listing, error)

	// Stat reports whether path exists in worktree, and its sha256.
	Stat(ctx context.Context, worktree, path string) (exists bool, sha256 string, err error)

	// WriteFile commits the bytes of the Files upload fileID as path, and
	// answers the worktree they landed in. sha256 is the lower-case hex digest
	// the bytes must have; others are refused.
	WriteFile(ctx context.Context, worktree, path, fileID, sha256, message string) (string, error)

	// Export copies a file into Files storage for groupID, or reports it
	// missing.
	Export(ctx context.Context, worktree, path, groupID string) (fileID string, missing bool, err error)
}

// HistoryEntry is one version of a file with its diff.
type HistoryEntry struct {
	Sha     string `json:"sha"`
	Date    string `json:"date"`
	Message string `json:"message"`
	// Author is the name of who made the commit, for a published draft who
	// published it, and Authors are those who changed the file in it.
	Author  string   `json:"author"`
	Authors []string `json:"authors"`
	// Version is the file's version (BlobVersion) from this commit on, "" when it
	// deleted the file; Before is the one until then, "" when the file is new.
	Version string `json:"version"`
	Before  string `json:"before"`
	Diff    string `json:"diff"`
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
	Path    string // relative to the store's root, forward slashes
	Content []byte // a write's bytes
	// Base is the version the caller read ("" = the file must not exist);
	// nil means "don't check".
	Base *string
}

// CommitRequest is the input to Committer.Commit.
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

// PublishRequest is the input to Publisher.Publish.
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
	// Outside are the changed files that are not the wiki's, by their path in
	// the repository: only InFolder has any, and a git answer never does.
	Outside []string `json:"-"`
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

// MetaPick chooses the details files a read returns: those in Names together
// with those whose name starts with Prefix. The zero value is every file. A
// store may answer more than was picked, so look files up by name.
type MetaPick struct {
	Names  []string
	Prefix string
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
