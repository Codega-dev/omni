// Package source turns a declared content source into an owned, incremental
// index sync.
//
// A source names a driver that can do two things: LIST everything the source
// should currently contain, and READ one listed item's bytes. Because the
// driver owns the listing, the syncer can diff it against what the index
// already holds — so deletions prune themselves, and unchanged items are
// skipped without being read. That is the property a push-only protocol
// cannot have: a producer that streams documents in has no idea what it did
// not send, so nothing can ever be removed on its behalf.
//
// The push handler (search.index) stays as the primitive underneath; a source
// is a declaration that drives it on a schedule the plugin owns.
//
// **invariant:** every Item a Driver returns from List has a non-empty ID that
// the same Driver's Read accepts.
package source

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"
)

// Driver kinds. Each maps to one constructor in NewDriver.
const (
	DriverFolder = "folder"
	DriverGit    = "git"
	DriverTable  = "table"
)

// DefaultTypes maps a file extension to the pipeline parser that should read
// it. An extension absent from a source's Types map is not indexed at all —
// that is the whole filter for binary files, images, and build junk.
var DefaultTypes = map[string]string{
	".go": "go",
	".md": "markdown",
	".ss": "slides",
}

// DefaultExclude are the path patterns no source should ever index: build
// output, vendored dependencies, test fixtures, and every dot-directory. The
// last one matters more than it looks — the git plugin clones into
// .garnish-git inside a checkout, and without it a folder source over that
// checkout would index thousands of files belonging to another repo.
var DefaultExclude = []string{".*", "node_modules", "vendor", "dist", "testdata", "shots", "web"}

// DefaultInterval is the sweep cadence for a source whose driver cannot tell
// us when it changed.
const DefaultInterval = 5 * time.Minute

// DefaultTableInterval is the backstop sweep cadence for a table source: row
// events carry freshness, so the sweep only catches what an event missed.
const DefaultTableInterval = time.Hour

// Item is one indexable unit a driver found.
type Item struct {
	// ID is the document id within the source — for file-backed drivers, the
	// slash-separated path relative to the source root.
	ID string

	// Version is an opaque token that changes iff the content changes, and
	// that the driver can produce WITHOUT reading the bytes. Empty means the
	// driver offers none, and the syncer must always re-read.
	Version string

	// Type is the pipeline source_type the content should be parsed with.
	Type string

	// Principals restrict who may see the document: empty means "visible to
	// everyone who can see the source". Folder and git items leave it nil.
	Principals []string

	ModTime time.Time
}

// Driver enumerates and reads the content of one source.
type Driver interface {
	// List enumerates everything the source should currently contain. The
	// returned slice is authoritative: anything indexed under this source and
	// absent here gets pruned.
	List(ctx context.Context) ([]Item, error)

	// Read returns the bytes for one item previously returned by List.
	Read(ctx context.Context, id string) ([]byte, error)
}

// Watcher is an optional Driver capability. A driver that can name the omni
// events meaning "my content may have changed" gets synced on those events
// instead of waiting for the next interval sweep.
type Watcher interface {
	WatchEvents() []string
}

// ItemWatcher is an optional Driver capability for sources whose events name
// the single item that changed. The manager subscribes to ItemEventField and,
// per event, calls Item for just that id — never a full List.
type ItemWatcher interface {
	// ItemEventField is the omni subscription field to listen on.
	ItemEventField() string

	// Item returns one item's current state, or ok=false when it is gone (or
	// must no longer be indexed).
	Item(ctx context.Context, id string) (item Item, ok bool, err error)
}

// Origins record how a source came to be declared. The distinction is what
// lets the config file be authoritative without discarding sources somebody
// declared at runtime.
const (
	// OriginConfig — declared in SEARCH_SOURCES. Converge owns these: it
	// creates them at startup and deletes the ones whose line disappeared.
	OriginConfig = "config"
	// OriginAPI — declared through search.source.add. Converge never touches
	// these, so a restart does not silently drop them.
	OriginAPI = "api"
	// OriginKBAuto — auto-detected from SEARCH_KB_ROOTS (see DiscoverKBRepos).
	// Converge owns these like config ones: a tree that appears is created,
	// one that disappears (or falls under a newly declared source) is
	// dropped with its documents.
	OriginKBAuto = "kb"
)

// Spec is a declared source: which driver, where it points, and what to take
// from it.
//
// **invariant:** after WithDefaults, ID and Driver are non-empty, Types is
// non-nil, Interval is positive, and Origin is one of OriginConfig,
// OriginAPI, or OriginKBAuto.
type Spec struct {
	ID       string            // also the repo_id results are attributed to
	Driver   string            // DriverFolder | DriverGit | DriverTable
	Location map[string]string // driver-specific; see each driver's doc
	Include  []string          // glob patterns; empty = everything with a known type
	Exclude  []string          // glob patterns; nil = DefaultExclude
	Types    map[string]string // extension → pipeline source_type
	Interval time.Duration     // sweep cadence; 0 = DefaultInterval

	// Origin is provenance, not configuration — it says who may change this
	// source, not how it is read.
	Origin string
}

// WithDefaults fills the unset fields and returns the result. It never mutates
// the receiver's maps or slices.
func (s Spec) WithDefaults() Spec {
	if s.Types == nil {
		s.Types = DefaultTypes
	}
	if s.Exclude == nil {
		s.Exclude = DefaultExclude
	}
	if s.Interval <= 0 {
		s.Interval = DefaultInterval
		if s.Driver == DriverTable {
			s.Interval = DefaultTableInterval
		}
	}
	if s.Location == nil {
		s.Location = map[string]string{}
	}
	if s.Origin == "" {
		s.Origin = OriginAPI
	}
	return s
}

// Validate reports whether the spec is usable.
func (s Spec) Validate() error {
	if s.ID == "" {
		return fmt.Errorf("source: id is required")
	}
	switch s.Driver {
	case DriverFolder:
		if s.Location["path"] == "" {
			return fmt.Errorf("source %q: folder driver needs location.path", s.ID)
		}
	case DriverGit:
		// repo/worktree/subpath are all optional — empty means the git
		// plugin's default handler prefix, default branch, and repo root.
	case DriverTable:
		if s.Location["table"] == "" {
			return fmt.Errorf("source %q: table driver needs location.table (the DSL table name, e.g. acme_Notes)", s.ID)
		}
	case "":
		return fmt.Errorf("source %q: driver is required", s.ID)
	default:
		return fmt.Errorf("source %q: unknown driver %q", s.ID, s.Driver)
	}
	return nil
}

// TypeFor returns the pipeline source_type for a path, and whether the source
// indexes that kind of file at all.
func (s Spec) TypeFor(relPath string) (string, bool) {
	ext := strings.ToLower(path.Ext(relPath))
	t, ok := s.Types[ext]
	return t, ok
}

// SkipSegment reports whether a single path segment — a directory or file name
// — is excluded. File-walking drivers use this to prune a directory before
// descending into it, which is the difference between skipping node_modules
// and walking it to discard every file individually.
func (s Spec) SkipSegment(name string) bool {
	for _, pat := range s.Exclude {
		if strings.Contains(pat, "/") {
			continue // a multi-segment pattern can't be judged from one name
		}
		if ok, _ := path.Match(pat, name); ok {
			return true
		}
	}
	return false
}

// Accepts reports whether a relative path should be indexed, and with which
// parser. Order is exclude, then include, then extension.
func (s Spec) Accepts(relPath string) (string, bool) {
	for _, pat := range s.Exclude {
		if matchPath(pat, relPath) {
			return "", false
		}
	}
	if len(s.Include) > 0 {
		matched := false
		for _, pat := range s.Include {
			if matchPath(pat, relPath) {
				matched = true
				break
			}
		}
		if !matched {
			return "", false
		}
	}
	return s.TypeFor(relPath)
}

// Deps are the outside world a driver may reach. Each driver uses only what
// it needs; a nil member is reported by the driver that requires it.
type Deps struct {
	// Call reaches another plugin's handler through the omni server.
	Call PluginCaller
	// Query runs a GraphQL query as this plugin (the plugin's own key).
	Query QueryFunc
	// DSL fetches the merged schema DSL (GET /schema/dsl).
	DSL DSLFunc
}

// QueryFunc runs a GraphQL query and decodes its data into into.
type QueryFunc func(ctx context.Context, query string, vars map[string]any, into any) error

// DSLFunc returns the current merged schema DSL.
type DSLFunc func(ctx context.Context) (string, error)

// NewDriver builds the driver a spec names. deps carries what drivers that
// reach beyond the local machine need; it may be zero for local drivers.
func NewDriver(s Spec, deps Deps) (Driver, error) {
	switch s.Driver {
	case DriverFolder:
		return NewFolderDriver(s), nil
	case DriverGit:
		if deps.Call == nil {
			return nil, fmt.Errorf("source %q: git driver needs a plugin caller", s.ID)
		}
		return NewGitDriver(s, deps.Call), nil
	case DriverTable:
		if deps.Query == nil || deps.DSL == nil {
			return nil, fmt.Errorf("source %q: table driver needs a GraphQL query function and a schema fetcher", s.ID)
		}
		return NewTableDriver(s, deps.Query, deps.DSL), nil
	default:
		return nil, fmt.Errorf("source %q: unknown driver %q", s.ID, s.Driver)
	}
}

// PluginCaller invokes another omni plugin's handler through the server and
// decodes the JSON response into result.
type PluginCaller func(ctx context.Context, handler string, body, result any) error
