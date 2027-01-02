package validate

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"

	"example.com/omni-plugin-wiki/internal/wikitree"
)

// File is one tracked file of a tree with its blob id.
type File struct {
	Path, Version string
}

// Listing is every tracked file of one tree at one commit.
type Listing struct {
	Head  string
	Files []File
}

// Source is where trees come from.
type Source interface {
	// Head is the commit the worktree ("" = trunk) is at. It must be much
	// cheaper than Listing.
	Head(ctx context.Context, worktree string) (string, error)
	// Listing lists every tracked file of the worktree.
	Listing(ctx context.Context, worktree string) (Listing, error)
	// Blob reads a file version by blob id.
	Blob(ctx context.Context, version string) ([]byte, error)
}

// Ref names one link, or one image when Img is set: page From's Idx-th
// entry of Links (or of Images).
type Ref struct {
	From string
	Idx  int
	Img  bool
}

// entry is the link or image a Ref names in parse p.
func (p *Parsed) entry(r Ref) Link {
	if r.Img {
		return p.Images[r.Idx]
	}
	return p.Links[r.Idx]
}

// Snapshot is the link index of one tree at one commit.
//
// **invariant:** inbound holds exactly the links and images that resolve
// (exactly, not by a case fix) to a file of the tree; unresolved holds every
// other link or image that names a file, so a view that adds files can
// re-resolve just those.
type Snapshot struct {
	Worktree, Head string

	all    everything
	policy Policy
	schema *Schema
	langs  Languages
	base   map[string][]string // lowercased base name -> non-page paths
	addrs  addresses
	moved  *Redirects

	kinds  []FileKind
	others map[string]other // files of kinds, by path

	files   map[string]string // path -> blob id
	fold    map[string][]string
	parsed  map[string]*Parsed // page path -> parse
	inbound map[string][]Ref
	unres   []Ref
}

func (s *Snapshot) has(p string) bool { _, ok := s.files[p]; return ok }
func (s *Snapshot) foldMatches(p string) []string {
	return s.fold[strings.ToLower(p)]
}
func (s *Snapshot) byName(name string) []string { return s.base[name] }
func (s *Snapshot) languages() Languages        { return s.langs }
func (s *Snapshot) byAddress(key string) []string {
	return s.addrs[key]
}
func (s *Snapshot) redirects() *Redirects { return s.moved }

// Files lists the tree's paths with their blob ids.
func (s *Snapshot) Files() map[string]string { return s.files }

// Engine builds snapshots and answers questions about them.
//
// Parsing is by blob id and kind of page: a page is parsed once, whatever tree or draft it
// appears in, so a draft costs only the blobs it changed. A snapshot is
// cached by (worktree, head) and its link index is built once.
type Engine struct {
	src    Source
	policy Policy
	schema *Schema
	langs  Languages
	kinds  []FileKind

	mu     sync.Mutex
	parsed map[string]*Parsed
	read   map[string]other // files of kinds, by blob id
	snaps  map[snapKey]*Snapshot
	order  []snapKey
}

type snapKey struct{ worktree, head string }

const (
	maxParsed    = 50000
	maxSnapshots = 16
)

// Option configures an Engine.
type Option func(*Engine)

// WithSchema turns on the front-matter rules: every page the engine checks is
// held to schema. Without it only the link and image rules run.
func WithSchema(s Schema) Option {
	return func(e *Engine) { e.schema = &s }
}

// WithLanguages has links found the way a wiki with these languages means them.
func WithLanguages(l Languages) Option {
	return func(e *Engine) { e.langs = l }
}

// NewEngine returns an engine reading trees from src.
func NewEngine(src Source, opts ...Option) *Engine {
	e := &Engine{src: src, parsed: map[string]*Parsed{}, read: map[string]other{}, snaps: map[snapKey]*Snapshot{}}
	for _, o := range opts {
		o(e)
	}
	return e
}

// Prime records the parse of a page the caller has already read, so a snapshot
// that holds that blob never fetches it.
func (e *Engine) Prime(path, version string, raw []byte) {
	if version == "" {
		return
	}
	version = parseKey(path, version)
	e.mu.Lock()
	_, ok := e.parsed[version]
	e.mu.Unlock()
	if ok {
		return
	}
	e.put(version, ParseFile(path, raw))
}

// Read returns the bytes of the file with this blob id.
func (e *Engine) Read(ctx context.Context, version string) ([]byte, error) {
	return e.src.Blob(ctx, version)
}

func (e *Engine) put(version string, p *Parsed) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.parsed) >= maxParsed {
		n := 0
		for k := range e.parsed {
			delete(e.parsed, k)
			if n++; n >= maxParsed/2 {
				break
			}
		}
	}
	e.parsed[version] = p
}

func (e *Engine) parsedFor(ctx context.Context, path, version string) (*Parsed, error) {
	key := parseKey(path, version)
	e.mu.Lock()
	p, ok := e.parsed[key]
	e.mu.Unlock()
	if ok {
		return p, nil
	}
	raw, err := e.src.Blob(ctx, version)
	if err != nil {
		return nil, err
	}
	p = ParseFile(path, raw)
	e.put(key, p)
	return p, nil
}

// Snapshot returns the link index of a worktree ("" = trunk) at its current
// commit, building it only when that commit has not been indexed.
//
// **Ensures:** the cost of a call is one Head, and on a new commit one
// Listing plus a read of each page blob not seen before.
func (e *Engine) Snapshot(ctx context.Context, worktree string) (*Snapshot, error) {
	head, err := e.src.Head(ctx, worktree)
	if err != nil {
		return nil, err
	}
	key := snapKey{worktree, head}
	e.mu.Lock()
	s := e.snaps[key]
	e.mu.Unlock()
	if s != nil {
		return s, nil
	}
	l, err := e.src.Listing(ctx, worktree)
	if err != nil {
		return nil, err
	}
	if l.Head != head {
		key = snapKey{worktree, l.Head}
		e.mu.Lock()
		s = e.snaps[key]
		e.mu.Unlock()
		if s != nil {
			return s, nil
		}
	}
	s, err = e.build(ctx, worktree, l)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	e.snaps[key] = s
	e.order = append(e.order, key)
	for len(e.order) > maxSnapshots {
		delete(e.snaps, e.order[0])
		e.order = e.order[1:]
	}
	e.mu.Unlock()
	return s, nil
}

// SnapshotAt is Snapshot for a caller who has just heard that the worktree is at head: an
// index that is there already costs nothing. The answer is at another commit when the
// worktree has moved since.
func (e *Engine) SnapshotAt(ctx context.Context, worktree, head string) (*Snapshot, error) {
	e.mu.Lock()
	s := e.snaps[snapKey{worktree, head}]
	e.mu.Unlock()
	if s != nil {
		return s, nil
	}
	return e.Snapshot(ctx, worktree)
}

func (e *Engine) build(ctx context.Context, worktree string, l Listing) (*Snapshot, error) {
	s := &Snapshot{
		Worktree: worktree, Head: l.Head,
		files:   make(map[string]string, len(l.Files)),
		fold:    map[string][]string{},
		parsed:  map[string]*Parsed{},
		inbound: map[string][]Ref{},
		policy:  e.policy,
		schema:  e.schema,
		langs:   e.langs,
		kinds:   e.kinds,
		base:    map[string][]string{},
	}
	for _, f := range l.Files {
		s.files[f.Path] = f.Version
		lc := strings.ToLower(f.Path)
		s.fold[lc] = append(s.fold[lc], f.Path)
		if !wikitree.IsPage(f.Path) {
			b := strings.ToLower(path.Base(f.Path))
			s.base[b] = append(s.base[b], f.Path)
		}
	}
	for _, f := range l.Files {
		if !wikitree.IsPage(f.Path) {
			if err := e.readOther(ctx, s, f); err != nil {
				return nil, fmt.Errorf("validate: read %s: %w", f.Path, err)
			}
			continue
		}
		p, err := e.parsedFor(ctx, f.Path, f.Version)
		if err != nil {
			return nil, fmt.Errorf("validate: read %s: %w", f.Path, err)
		}
		s.parsed[f.Path] = p
	}
	pages := slices.Collect(maps.Keys(s.parsed))
	slices.Sort(pages)
	s.addrs = s.langs.addressesOf(pages)
	if v, ok := s.files[RedirectsFile]; ok {
		raw, err := e.src.Blob(ctx, v)
		if err != nil {
			return nil, fmt.Errorf("validate: read %s: %w", RedirectsFile, err)
		}
		s.moved, _ = ParseRedirects(raw)
	}
	for from, p := range s.parsed {
		for i, lk := range p.Links {
			path, ok := linkedFile(s, from, lk.Target)
			switch {
			case path != "":
				s.inbound[path] = append(s.inbound[path], Ref{from, i, false})
			case ok:
				s.unres = append(s.unres, Ref{from, i, false})
			}
		}
		for i, im := range p.Images {
			file, named := linkedImage(s, from, im.Target)
			switch {
			case file != "":
				s.inbound[file] = append(s.inbound[file], Ref{from, i, true})
			case named:
				s.unres = append(s.unres, Ref{from, i, true})
			}
		}
	}
	for _, refs := range s.inbound {
		sortRefs(refs)
	}
	sortRefs(s.unres)
	return s, nil
}

func sortRefs(r []Ref) {
	sort.Slice(r, func(i, j int) bool {
		if r[i].From != r[j].From {
			return r[i].From < r[j].From
		}
		if r[i].Img != r[j].Img {
			return !r[i].Img
		}
		return r[i].Idx < r[j].Idx
	})
}

// linkedFile resolves a link that names a file. named is false for links
// that name none (external, empty, same-page anchors); file is "" when the
// link names a file that does not exist.
func linkedFile(fs fileSet, from, target string) (file string, named bool) {
	if target == "" || external(target) {
		return "", false
	}
	written, _, _ := splitTarget(target)
	if written == "" {
		return "", false
	}
	return resolve(fs, from, target).File, true
}

// ResolveLink is where a link written in the page at from leads in a tree, for
// callers outside the rules. has reports whether the tree holds a file.
//
// **Ensures:** named is false for a link that names no file of the wiki (another
// site, any scheme, only a #anchor); otherwise file is what it leads to, "" when
// the tree holds none.
func ResolveLink(l Languages, has func(path string) bool, from, target string) (file string, named bool) {
	return linkedFile(langSet{has, l}, from, target)
}

// langSet is a pathSet of a wiki with languages.
type langSet struct {
	pathSet
	l Languages
}

func (s langSet) languages() Languages { return s.l }

// Site is a wiki's pages and redirects, for finding what an address leads to without
// a Snapshot.
type Site struct {
	langSet
	addrs addresses
	moved *Redirects
}

// NewSite makes one from the paths of the pages and the redirects, nil for none.
func NewSite(l Languages, pages []string, moved *Redirects) *Site {
	have := make(map[string]bool, len(pages))
	for _, p := range pages {
		have[p] = true
	}
	return &Site{langSet{func(p string) bool { return have[p] }, l}, l.addressesOf(pages), moved}
}

func (s *Site) byAddress(key string) []string { return s.addrs[key] }
func (s *Site) redirects() *Redirects         { return s.moved }

// Resolve is ResolveLink with the wiki's redirects and the pages found by their
// address as a site generator writes it. away is the address of the application a
// redirect gives, when there is one and no file.
//
// **Ensures:** it is the answer the broken_link rule uses, so a link that passes is a
// link that opens. A link that does not pass and has one repair, which the rule names
// (its letter case, or a "/" in front), opens what that leads to: a reader is not
// turned away for it.
func (s *Site) Resolve(from, target string) (file, away string) {
	if target == "" || external(target) {
		return "", ""
	}
	if written, _, _ := splitTarget(target); written == "" {
		return "", ""
	}
	r := resolve(s, from, target)
	if r.File == "" && len(r.Fixes) == 1 {
		r = resolve(s, from, r.Fixes[0].Replace)
	}
	return r.File, r.Away
}

// linkedImage resolves an image that names a file; see linkedFile.
func linkedImage(fs fileSet, from, target string) (file string, named bool) {
	r := resolveImage(fs, from, target, false)
	return r.File, r.Named
}

// View is a snapshot with unsaved page texts laid over it and files removed.
//
// **invariant:** a View never changes after NewView; Overlay paths exist in
// it, removed paths do not, and an overlay path wins over a removal.
type View struct {
	snap    *Snapshot
	overlay map[string]*Parsed
	removed map[string]bool
	others  map[string]other // the overlay's files of kinds

	checked sync.Once
	checks  map[string][]Finding // of the files of kinds

	once  sync.Once
	extra map[string][]Ref // links that resolve in this view but not in the snapshot's index
}

// NewView lays overlay (path to source) and removed over a snapshot.
func NewView(s *Snapshot, overlay map[string]string, removed []string) *View {
	v := &View{snap: s, overlay: map[string]*Parsed{}, removed: map[string]bool{}, others: map[string]other{}}
	v.lay(overlay, removed)
	return v
}

// lay puts overlay and removed on top of the view.
func (v *View) lay(overlay map[string]string, removed []string) {
	for _, r := range removed {
		delete(v.overlay, r)
		delete(v.others, r)
		v.removed[r] = true
	}
	for p, src := range overlay {
		delete(v.removed, p)
		if wikitree.IsPage(p) {
			v.overlay[p] = ParseFile(p, []byte(src))
			continue
		}
		v.overlay[p] = nil
		if k, ok := kindOf(v.snap.kinds, p); ok {
			v.others[p] = k.read([]byte(src))
		}
	}
}

// DraftView is what publishing a draft would produce when git merges it
// cleanly: trunk with the draft's own changes taken from the draft's tree,
// then overlay and removed laid on top as NewView lays them.
//
// changed lists the paths the draft added, modified or deleted since its
// merge base with trunk (git.changes); a path the draft's tree lacks is a
// delete. Trunk's own later changes to other files stay, as the merge keeps
// them.
//
// **Requires:** trunk and draft are snapshots of the same repository.
// **Ensures:** the view lies over trunk, so Validate(NewView(trunk), DraftView,
// changed) marks as new exactly the errors publishing would add. A file both
// sides changed is taken from the draft; git merges such a file three ways
// (or reports a conflict), so lines trunk added to it are not checked here.
func DraftView(trunk, draft *Snapshot, changed []string, overlay map[string]string, removed []string) *View {
	v := &View{snap: trunk, overlay: map[string]*Parsed{}, removed: map[string]bool{}, others: map[string]other{}}
	for _, p := range changed {
		if _, ok := draft.files[p]; ok {
			v.overlay[p] = draft.parsed[p] // nil for a file that is not a page
			if o, ok := draft.others[p]; ok {
				v.others[p] = o
			}
		} else {
			v.removed[p] = true
		}
	}
	v.lay(overlay, removed)
	return v
}

// Snapshot is the tree this view lies over.
func (v *View) Snapshot() *Snapshot { return v.snap }

func (v *View) has(p string) bool {
	if _, ok := v.overlay[p]; ok {
		return true
	}
	return !v.removed[p] && v.snap.has(p)
}

func (v *View) languages() Languages { return v.snap.langs }

func (v *View) redirects() *Redirects { return v.snap.moved }

func (v *View) byAddress(key string) []string {
	var out []string
	for _, p := range v.snap.byAddress(key) {
		if v.has(p) {
			out = append(out, p)
		}
	}
	for o, pp := range v.overlay {
		if pp != nil && !slices.Contains(out, o) && v.languages().pageKey(o) == key {
			out = append(out, o)
		}
	}
	return out
}

func (v *View) byName(name string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range v.snap.byName(name) {
		if !v.removed[m] || v.overlay[m] != nil {
			seen[m] = true
			out = append(out, m)
		}
	}
	for o, pp := range v.overlay {
		if pp == nil && !seen[o] && !wikitree.IsPage(o) && strings.ToLower(path.Base(o)) == name {
			out = append(out, o)
		}
	}
	return out
}

func (v *View) foldMatches(p string) []string {
	lp := strings.ToLower(p)
	seen := map[string]bool{}
	var out []string
	for _, m := range v.snap.foldMatches(p) {
		if !v.removed[m] || v.overlay[m] != nil {
			seen[m] = true
			out = append(out, m)
		}
	}
	for o := range v.overlay {
		if !seen[o] && strings.ToLower(o) == lp {
			out = append(out, o)
		}
	}
	return out
}

// page is the parse of a page of this view, nil when there is none.
func (v *View) page(p string) *Parsed {
	if pp, ok := v.overlay[p]; ok {
		return pp
	}
	if v.removed[p] {
		return nil
	}
	return v.snap.parsed[p]
}

// Exists reports whether path is a file of this view.
func (v *View) Exists(p string) bool { return v.has(p) }

// Pages lists the page paths of the view, sorted.
func (v *View) Pages() []string {
	var out []string
	for p := range v.snap.parsed {
		if !v.removed[p] || v.overlay[p] != nil {
			out = append(out, p)
		}
	}
	for p, pp := range v.overlay {
		if pp != nil && v.snap.parsed[p] == nil {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// Inbound lists the links of this view that resolve to file p, sorted.
//
// **Ensures:** the cost is the overlay's links plus the snapshot's
// unresolved links, once per view, plus the entry for p; no page outside the
// overlay is re-read. Images are not links: see InboundAll.
func (v *View) Inbound(p string) []Ref {
	var out []Ref
	for _, r := range v.InboundAll(p) {
		if !r.Img {
			out = append(out, r)
		}
	}
	return out
}

// InboundAll is Inbound with the images that resolve to p as well.
func (v *View) InboundAll(p string) []Ref {
	v.once.Do(v.buildExtra)
	var out []Ref
	for _, r := range v.snap.inbound[p] {
		if _, over := v.overlay[r.From]; over || v.removed[r.From] {
			continue
		}
		out = append(out, r)
	}
	out = append(out, v.extra[p]...)
	sortRefs(out)
	return out
}

func (v *View) buildExtra() {
	v.extra = map[string][]Ref{}
	for from, pp := range v.overlay {
		if pp == nil {
			continue
		}
		for i, lk := range pp.Links {
			if f, _ := linkedFile(v, from, lk.Target); f != "" {
				v.extra[f] = append(v.extra[f], Ref{from, i, false})
			}
		}
		for i, im := range pp.Images {
			if f, _ := linkedImage(v, from, im.Target); f != "" {
				v.extra[f] = append(v.extra[f], Ref{from, i, true})
			}
		}
	}
	for _, r := range v.snap.unres {
		if _, over := v.overlay[r.From]; over || v.removed[r.From] {
			continue
		}
		lk := v.snap.parsed[r.From].entry(r)
		lookup := linkedFile
		if r.Img {
			lookup = linkedImage
		}
		if f, _ := lookup(v, r.From, lk.Target); f != "" {
			v.extra[f] = append(v.extra[f], r)
		}
	}
}

// Link returns the link a Ref names.
func (v *View) Link(r Ref) Link { return v.page(r.From).entry(r) }

