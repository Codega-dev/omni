package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni-plugin-wiki/internal/backend"
	"example.com/omni-plugin-wiki/internal/validate"
	"example.com/omni-plugin-wiki/internal/wikitree"
	"example.com/omni/plugin"
)

// wtRepo is an in-memory git repo with real worktree semantics: a trunk and
// draft trees, atomic commits with base checks, and a head per tree. Views
// bound to a worktree are Stores, so a
// server wired as src=at("") and gitAt=at(id) behaves like the git backend.
// The repo itself is the server's drafts and publisher (changes, a three-way publish,
// creators) and, through wtVal, the validation engine's source.
type wtRepo struct {
	mu          sync.Mutex
	trunk       map[string]string
	drafts      map[string]map[string]string
	heads       map[string]string // tree id ("" = trunk) → head
	commitCalls int
	headCalls   int
	lastReq     backend.CommitRequest
	blobs       map[string]string
	seq         int

	// bases is each draft's merge base tree; trees every tree by its head;
	// creators each draft's creator (draft.json).
	bases map[string]map[string]string
	// baseHeads is the commit of each draft's merge base.
	baseHeads map[string]string
	trees     map[string]map[string]string
	creators  map[string]string
	// ages is when files last changed, and agesAsked how often that was asked.
	ages      map[string]time.Time
	agesAsked int
	// published is the expect_head of every landed publish.
	published []string
	// losePublishReply makes the next Publish land and still fail, and
	// loseCommitReply the next Commit. discardErr makes a discard fail.
	losePublishReply, loseCommitReply bool
	discardErr                        error
	// publishErr fails Publish before it looks at anything.
	publishErr error
	// beforeCommit, beforePublish and beforeMetaWrite run outside the lock
	// before a Commit, Publish or WriteMeta is applied, to land a competing
	// change; each runs while it returns true, then disarms.
	beforeCommit, beforePublish, beforeMetaWrite func() bool
	// afterCommit is the same, after a Commit and before its answer.
	afterCommit func() bool

	// meta is each draft's details branch; metaSeq numbers its commits.
	meta    map[string]*fakeMeta
	metaSeq int
	// metaReads is what every ReadMeta picked. metaReadErr and metaWriteErr
	// make reading and writing details fail.
	metaReads                 []backend.MetaPick
	metaReadErr, metaWriteErr error
	// updated is each draft's "updated" time, when a test sets one.
	updated map[string]string
	// changesErr makes Changes fail for a draft.
	changesErr map[string]error
	// changesCalls counts Changes calls per draft.
	changesCalls map[string]int
}

// fakeMeta is a draft's details branch: files and the version (commit) of
// the last write.
type fakeMeta struct {
	version string
	files   map[string][]byte
}

func newWtRepo(files map[string]string) *wtRepo {
	r := &wtRepo{
		trunk: map[string]string{}, drafts: map[string]map[string]string{},
		heads: map[string]string{"": "trunk-0"}, blobs: map[string]string{},
		bases: map[string]map[string]string{}, trees: map[string]map[string]string{},
		baseHeads: map[string]string{},
		creators:  map[string]string{}, meta: map[string]*fakeMeta{}, updated: map[string]string{},
		changesErr: map[string]error{}, changesCalls: map[string]int{},
	}
	for p, c := range files {
		r.trunk[p] = c
		r.blobs[backend.BlobVersion([]byte(c))] = c
	}
	r.trees["trunk-0"] = copyTree(r.trunk)
	return r
}

func copyTree(t map[string]string) map[string]string {
	out := make(map[string]string, len(t))
	for p, c := range t {
		out[p] = c
	}
	return out
}

// runHook runs and re-arms (or disarms) a hook; callers do not hold mu.
func (r *wtRepo) runHook(h *func() bool) {
	r.mu.Lock()
	fn := *h
	r.mu.Unlock()
	if fn == nil {
		return
	}
	keep := fn()
	if !keep {
		r.mu.Lock()
		*h = nil
		r.mu.Unlock()
	}
}

// setLocked replaces tree id with t at a new head. Callers hold mu.
func (r *wtRepo) setLocked(id string, t map[string]string) {
	for _, c := range t {
		r.blobs[backend.BlobVersion([]byte(c))] = c
	}
	if id == "" {
		r.trunk = t
	} else {
		r.drafts[id] = t
	}
	r.seq++
	name := id
	if name == "" {
		name = "trunk"
	}
	r.heads[id] = fmt.Sprintf("%s-%d", name, r.seq)
	r.trees[r.heads[id]] = copyTree(t)
}

// land changes tree id directly (a competing writer): a nil content deletes.
func (r *wtRepo) land(id string, files map[string]*string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := copyTree(r.tree(id))
	for p, c := range files {
		if c == nil {
			delete(next, p)
		} else {
			next[p] = *c
		}
	}
	r.setLocked(id, next)
}

func str(s string) *string { return &s }

// wtVal is the validation engine's view of a wtRepo.
type wtVal struct{ r *wtRepo }

func (w wtVal) Head(_ context.Context, wt string) (string, error) {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	w.r.headCalls++
	if wt != "" && w.r.drafts[wt] == nil {
		return "", fmt.Errorf("fake: no worktree %q", wt)
	}
	return w.r.heads[wt], nil
}

func (w wtVal) Listing(_ context.Context, wt string) (validate.Listing, error) {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	t := w.r.tree(wt)
	if t == nil {
		return validate.Listing{}, fmt.Errorf("fake: no worktree %q", wt)
	}
	l := validate.Listing{Head: w.r.heads[wt]}
	for p, c := range t {
		l.Files = append(l.Files, validate.File{Path: p, Version: backend.BlobVersion([]byte(c))})
	}
	return l, nil
}

func (w wtVal) Blob(_ context.Context, v string) ([]byte, error) {
	w.r.mu.Lock()
	defer w.r.mu.Unlock()
	c, ok := w.r.blobs[v]
	if !ok {
		return nil, fmt.Errorf("fake: no blob %q", v)
	}
	return []byte(c), nil
}

// verOf is a file's version in a tree, "" when absent.
func verOf(t map[string]string, p string) string {
	if c, ok := t[p]; ok {
		return backend.BlobVersion([]byte(c))
	}
	return ""
}

func (r *wtRepo) Changes(_ context.Context, draft string) (backend.Changes, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.changesCalls[draft]++
	if err := r.changesErr[draft]; err != nil {
		return backend.Changes{}, err
	}
	d := r.drafts[draft]
	if d == nil {
		return backend.Changes{}, fmt.Errorf("fake: no worktree %q", draft)
	}
	base := r.bases[draft]
	out := backend.Changes{Head: r.heads[draft], Trunk: r.heads[""], Base: r.baseHeads[draft]}
	seen := map[string]bool{}
	for _, t := range []map[string]string{base, d} {
		for p := range t {
			if seen[p] {
				continue
			}
			seen[p] = true
			b, n := verOf(base, p), verOf(d, p)
			switch {
			case b == n:
			case b == "":
				out.Files = append(out.Files, backend.Change{Path: p, Status: "A", Version: n})
			case n == "":
				out.Files = append(out.Files, backend.Change{Path: p, Status: "D", OldVersion: b})
			default:
				out.Files = append(out.Files, backend.Change{Path: p, Status: "M", Version: n, OldVersion: b})
			}
		}
	}
	return out, nil
}

// Publish is a three-way merge of the draft into trunk with git.publish's
// guards: expect_head first, then expect_trunk, then conflicts.
func (r *wtRepo) Publish(_ context.Context, req backend.PublishRequest) (backend.PublishResult, error) {
	if r.publishErr != nil {
		return backend.PublishResult{}, r.publishErr
	}
	r.runHook(&r.beforePublish)
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.drafts[req.Draft]
	if d == nil {
		return backend.PublishResult{}, fmt.Errorf("fake: unknown draft %q", req.Draft)
	}
	if req.ExpectHead == "" {
		return backend.PublishResult{}, errors.New("fake: publish needs expect_head")
	}
	if req.ExpectHead != r.heads[req.Draft] {
		return backend.PublishResult{Status: backend.PublishMoved, Head: r.heads[req.Draft]}, nil
	}
	if req.ExpectTrunk != "" && req.ExpectTrunk != r.heads[""] {
		return backend.PublishResult{Status: backend.PublishTrunkMoved, Trunk: r.heads[""]}, nil
	}
	merged, conflicts := r.mergeLocked(req.Draft)
	if len(conflicts) > 0 {
		return backend.PublishResult{Status: backend.PublishConflict, Trunk: r.heads[""], Files: conflicts}, nil
	}
	before := r.heads[""]
	r.setLocked("", merged)
	r.published = append(r.published, req.ExpectHead)
	if req.KeepDraft {
		r.bases[req.Draft], r.baseHeads[req.Draft] = copyTree(d), r.heads[req.Draft]
	} else {
		r.dropLocked(req.Draft)
	}
	if r.losePublishReply {
		r.losePublishReply = false
		return backend.PublishResult{}, errors.New("fake: connection reset")
	}
	return backend.PublishResult{Status: backend.PublishPublished, Commit: r.heads[""], TrunkBefore: before, TrunkAfter: r.heads[""]}, nil
}

// dropLocked forgets a draft. Callers hold mu.
func (r *wtRepo) dropLocked(id string) {
	delete(r.drafts, id)
	delete(r.bases, id)
	delete(r.baseHeads, id)
	delete(r.creators, id)
	delete(r.heads, id)
	delete(r.meta, id)
}

// mergeLocked merges a draft and trunk file by file. Callers hold mu.
func (r *wtRepo) mergeLocked(draft string) (merged map[string]string, conflicts []backend.ConflictFile) {
	base, d, trunk := r.bases[draft], r.drafts[draft], r.trunk
	merged = map[string]string{}
	seen := map[string]bool{}
	for _, t := range []map[string]string{base, d, trunk} {
		for p := range t {
			if seen[p] {
				continue
			}
			seen[p] = true
			b, dv, tv := verOf(base, p), verOf(d, p), verOf(trunk, p)
			pick := ""
			switch {
			case dv == b:
				pick = tv
			case tv == b || tv == dv:
				pick = dv
			default:
				conflicts = append(conflicts, backend.ConflictFile{Path: p, BaseVersion: b, DraftVersion: dv, TrunkVersion: tv})
				continue
			}
			if pick != "" {
				merged[p] = r.blobs[pick]
			}
		}
	}
	sort.Slice(conflicts, func(i, j int) bool { return conflicts[i].Path < conflicts[j].Path })
	return merged, conflicts
}

func (r *wtRepo) DraftDetails(_ context.Context, draft string) (backend.DraftDetails, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drafts[draft] == nil {
		return backend.DraftDetails{}, fmt.Errorf("fake: no worktree %q", draft)
	}
	return r.detailsLocked(draft), nil
}

// detailsLocked parses a draft's draft.json. Callers hold mu.
func (r *wtRepo) detailsLocked(draft string) backend.DraftDetails {
	var d backend.DraftDetails
	if m := r.meta[draft]; m != nil {
		_ = json.Unmarshal(m.files["draft.json"], &d)
	}
	return d
}

// initMetaLocked gives a new draft its first details record, as the git
// plugin does. Callers hold mu.
func (r *wtRepo) initMetaLocked(id, creator, name string) {
	raw, _ := json.Marshal(backend.DraftDetails{Creator: creator, Created: "2026-12-17T09:00:00Z", Name: name})
	r.metaSeq++
	r.meta[id] = &fakeMeta{version: fmt.Sprintf("meta-%d", r.metaSeq), files: map[string][]byte{"draft.json": raw}}
}

// Drafts lists every draft with its details, as git.drafts.list does.
func (r *wtRepo) Drafts(context.Context) ([]backend.DraftRow, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []backend.DraftRow
	for id := range r.drafts {
		row := backend.DraftRow{ID: id, Head: r.heads[id], Updated: r.updated[id], Ahead: 1, Pushed: true, Details: r.detailsLocked(id)}
		if m := r.meta[id]; m != nil {
			row.MetaVersion = m.version
		}
		out = append(out, row)
	}
	return out, nil
}

// ReadMeta returns the details files pick names, and the version.
func (r *wtRepo) ReadMeta(_ context.Context, draft string, pick backend.MetaPick) (backend.MetaState, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metaReads = append(r.metaReads, pick)
	if err := r.metaReadErr; err != nil {
		return backend.MetaState{}, err
	}
	if r.drafts[draft] == nil {
		return backend.MetaState{}, fmt.Errorf("fake: no worktree %q", draft)
	}
	all := pick.Names == nil && pick.Prefix == ""
	st := backend.MetaState{Files: map[string][]byte{}}
	if m := r.meta[draft]; m != nil {
		st.Version = m.version
		for n, b := range m.files {
			if all || slices.Contains(pick.Names, n) || pick.Prefix != "" && strings.HasPrefix(n, pick.Prefix) {
				st.Files[n] = append([]byte(nil), b...)
			}
		}
	}
	return st, nil
}

// WriteMeta applies details ops as one commit under the lock, with the git
// plugin's rules: a base that is not the current version is stale, an append
// needs no base.
func (r *wtRepo) WriteMeta(_ context.Context, draft string, base *string, ops []backend.MetaOp) (backend.MetaWriteResult, error) {
	r.runHook(&r.beforeMetaWrite)
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.metaWriteErr; err != nil {
		return backend.MetaWriteResult{}, err
	}
	if r.drafts[draft] == nil {
		return backend.MetaWriteResult{}, fmt.Errorf("fake: no worktree %q", draft)
	}
	m := r.meta[draft]
	if m == nil {
		m = &fakeMeta{files: map[string][]byte{}}
	}
	if base != nil && *base != m.version {
		return backend.MetaWriteResult{Status: backend.MetaStale, Version: m.version}, nil
	}
	files := map[string][]byte{}
	for n, b := range m.files {
		files[n] = b
	}
	for _, op := range ops {
		switch op.Op {
		case backend.MetaPut:
			files[op.Name] = append([]byte(nil), op.Content...)
			r.blobs[backend.BlobVersion(op.Content)] = string(op.Content)
		case backend.MetaAppend:
			files[op.Name] = append(append([]byte(nil), files[op.Name]...), op.Content...)
		case backend.MetaDelete:
			delete(files, op.Name)
		}
	}
	r.metaSeq++
	r.meta[draft] = &fakeMeta{version: fmt.Sprintf("meta-%d", r.metaSeq), files: files}
	return backend.MetaWriteResult{Status: backend.MetaWritten, Version: r.meta[draft].version}, nil
}

func (r *wtRepo) tree(wt string) map[string]string {
	if wt == "" {
		return r.trunk
	}
	return r.drafts[wt]
}

func (r *wtRepo) at(wt string) *wtView { return &wtView{wtRepo: r, r: r, wt: wt} }

// wtView is the repository bound to one worktree. The embedded wtRepo answers
// what names its draft in the call.
type wtView struct {
	*wtRepo
	r  *wtRepo
	wt string
}

// Capabilities is all but blobs, which the fake has none of.
func (v *wtView) Capabilities() []backend.Capability {
	return []backend.Capability{backend.CapReader, backend.CapVersions, backend.CapCommit,
		backend.CapDrafts, backend.CapPublish, backend.CapDraftFiles}
}

func (v *wtView) List(context.Context) ([]backend.FileMeta, error) {
	v.r.mu.Lock()
	defer v.r.mu.Unlock()
	t := v.r.tree(v.wt)
	if t == nil {
		return nil, fmt.Errorf("fake: no worktree %q", v.wt)
	}
	var out []backend.FileMeta
	for p, c := range t {
		if wikitree.IsPage(p) {
			out = append(out, backend.FileMeta{Path: p, Version: backend.BlobVersion([]byte(c))})
		}
	}
	return out, nil
}

func (v *wtView) Read(_ context.Context, path string) ([]byte, error) {
	v.r.mu.Lock()
	defer v.r.mu.Unlock()
	t := v.r.tree(v.wt)
	c, ok := t[path]
	if !ok {
		return nil, fmt.Errorf("fake: no file %q in %q", path, v.wt)
	}
	return []byte(c), nil
}

func (v *wtView) Head(context.Context) (string, error) {
	v.r.mu.Lock()
	defer v.r.mu.Unlock()
	return v.r.heads[v.wt], nil
}

func (v *wtView) ReadVersion(_ context.Context, version string) ([]byte, error) {
	v.r.mu.Lock()
	defer v.r.mu.Unlock()
	c, ok := v.r.blobs[version]
	if !ok {
		return nil, fmt.Errorf("fake: no blob %q", version)
	}
	return []byte(c), nil
}

var nonSlug = regexp.MustCompile(`[^a-z0-9]+`)

func (v *wtView) Commit(ctx context.Context, req backend.CommitRequest) (backend.CommitResult, error) {
	r := v.r
	r.runHook(&r.beforeCommit)
	defer r.runHook(&r.afterCommit)
	r.mu.Lock()
	defer r.mu.Unlock()
	id := req.Worktree
	base := r.tree(id)
	if id != "" && base == nil {
		return backend.CommitResult{}, fmt.Errorf("fake: unknown worktree %q", id)
	}
	if id == "" && req.From != "" {
		if base = r.trees[req.From]; base == nil {
			return backend.CommitResult{}, fmt.Errorf("fake: unknown trunk commit %q", req.From)
		}
	}
	if req.ExpectHead != "" && req.ExpectHead != r.heads[id] {
		return backend.CommitResult{Status: backend.StatusMoved, Worktree: id, Head: r.heads[id]}, nil
	}
	cur := func(p string) string { return verOf(base, p) }
	var stale []backend.StaleFile
	for _, op := range req.Ops {
		if op.Base != nil && *op.Base != cur(op.Path) {
			stale = append(stale, backend.StaleFile{Path: op.Path, Base: *op.Base, Current: cur(op.Path)})
		}
	}
	if len(stale) > 0 {
		return backend.CommitResult{Status: backend.StatusStale, Worktree: id, Head: r.heads[id], Stale: stale}, nil
	}
	created := id == ""
	next := copyTree(base)
	if req.MergeTrunk != "" {
		if req.MergeTrunk != r.heads[""] {
			return backend.CommitResult{Status: backend.StatusTrunkMoved, Worktree: id, Head: r.heads[id], Trunk: r.heads[""]}, nil
		}
		merged, conflicts := r.mergeLocked(id)
		if len(conflicts) > 0 {
			return backend.CommitResult{Status: backend.StatusConflict, Worktree: id, Head: r.heads[id], Trunk: r.heads[""], Files: conflicts}, nil
		}
		next = merged
		r.bases[id], r.baseHeads[id] = copyTree(r.trunk), r.heads[""]
	}
	versions := map[string]string{}
	for _, op := range req.Ops {
		switch op.Op {
		case backend.OpWrite:
			next[op.Path] = string(op.Content)
			versions[op.Path] = backend.BlobVersion(op.Content)
		case backend.OpRemove:
			if _, ok := next[op.Path]; !ok {
				return backend.CommitResult{}, fmt.Errorf("fake: remove of absent %s", op.Path)
			}
			delete(next, op.Path)
			versions[op.Path] = ""
		}
	}
	if created {
		name := req.DraftName
		if name == "" {
			name = "ana-" + req.Message
		}
		slug := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
		id = slug
		for n := 2; r.drafts[id] != nil; n++ {
			id = fmt.Sprintf("%s-%d", slug, n)
		}
		r.bases[id], r.baseHeads[id] = copyTree(base), r.heads[""]
		if ident, ok := plugin.IdentityFromContext(ctx); ok {
			r.creators[id] = ident.Email
			if r.creators[id] == "" {
				r.creators[id] = ident.UserID
			}
		}
		r.initMetaLocked(id, r.creators[id], req.Message)
	}
	r.setLocked(id, next)
	r.commitCalls++
	r.lastReq = req
	if r.loseCommitReply {
		r.loseCommitReply = false
		return backend.CommitResult{}, errors.New("fake: connection reset")
	}
	return backend.CommitResult{
		Status: backend.StatusCommitted, Worktree: id, Commit: r.heads[id],
		Created: created, Pushed: true, Versions: versions,
	}, nil
}

func (v *wtView) CreateDraft(ctx context.Context, name string) (backend.Draft, error) {
	res, err := v.Commit(ctx, backend.CommitRequest{Message: name, DraftName: name, AllowEmpty: true})
	if err != nil {
		return backend.Draft{}, err
	}
	return backend.Draft{ID: res.Worktree, Name: name}, nil
}
func (v *wtView) DiscardDraft(_ context.Context, id string) error {
	v.r.mu.Lock()
	defer v.r.mu.Unlock()
	if v.r.drafts[id] == nil {
		return fmt.Errorf("fake: unknown draft %q", id)
	}
	if v.r.discardErr != nil {
		return v.r.discardErr
	}
	v.r.dropLocked(id)
	return nil
}
func (v *wtView) Changed(_ context.Context, _, path string) (time.Time, error) {
	v.r.mu.Lock()
	defer v.r.mu.Unlock()
	v.r.agesAsked++
	return v.r.ages[path], nil
}
func (v *wtView) History(context.Context, string, string, int) ([]backend.HistoryEntry, error) {
	return []backend.HistoryEntry{{Sha: "s1", Date: "2026-01-01", Message: "m"}}, nil
}

func wtServer(t *testing.T, files map[string]string) (*server, *wtRepo) {
	t.Helper()
	r := newWtRepo(files)
	s := &server{src: r.at("")}
	s.gitAt = func(wt string) (backend.Store, error) { return r.at(wt), nil }
	s.val = validate.NewEngine(wtVal{r}, validate.WithSchema(validateSchema()))
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	return s, r
}

func page(title, body string) string { return "---\ntitle: " + title + "\n---\n" + body + "\n" }

func ver(content string) string { return backend.BlobVersion([]byte(content)) }

type manyOut struct {
	Status   string            `json:"status"`
	Draft    string            `json:"draft"`
	Commit   string            `json:"commit"`
	Created  bool              `json:"created"`
	Versions map[string]string `json:"versions"`
	Head     string            `json:"head"`
	Stale    []struct {
		Path           string `json:"path"`
		BaseVersion    string `json:"base_version"`
		CurrentVersion string `json:"current_version"`
	} `json:"stale"`
}

func saveMany(t *testing.T, s *server, req map[string]any) manyOut {
	t.Helper()
	var out manyOut
	if err := json.Unmarshal(callHandler(t, s.saveMany, req), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPage_VersionRoundTrip: wiki.page answers the blob id of the bytes it
// serves, a save answers the new file's version, and the old version still
// reads back its old text through page {version}.
func TestPage_VersionRoundTrip(t *testing.T) {
	v1 := page("Refunds", "old text")
	s, _ := wtServer(t, map[string]string{"guides/refunds.md": v1})

	var p pageOut2
	p.load(t, s, map[string]any{"slug": "guides/refunds"})
	if p.Version != ver(v1) || p.Head != "trunk-0" || p.Path != "guides/refunds.md" {
		t.Errorf("page = %+v", p)
	}
	// By path gives the same file.
	var byPath pageOut2
	byPath.load(t, s, map[string]any{"path": "guides/refunds.md"})
	if byPath.Version != p.Version {
		t.Errorf("by path = %+v", byPath)
	}

	v2 := page("Refunds", "new text")
	out := saveMany(t, s, map[string]any{
		"message": "Reword refunds",
		"files":   []any{map[string]any{"path": "guides/refunds.md", "source": v2, "base_version": p.Version}},
	})
	if out.Status != "saved" || out.Versions["guides/refunds.md"] != ver(v2) {
		t.Fatalf("out = %+v", out)
	}
	var inDraft pageOut2
	inDraft.load(t, s, map[string]any{"path": "guides/refunds.md", "draft": out.Draft})
	if inDraft.Version != ver(v2) || inDraft.Head == "" || inDraft.Head == "trunk-0" {
		t.Errorf("draft page = %+v", inDraft)
	}
	var old pageOut2
	old.load(t, s, map[string]any{"path": "guides/refunds.md", "version": p.Version})
	if old.Source != v1 || old.Body != "old text\n" || old.Title != "Refunds" || old.Version != p.Version {
		t.Errorf("old version = %+v", old)
	}
	if err := callHandlerErr(t, s.page, map[string]any{"version": "deadbeef"}); err == nil {
		t.Error("unknown version served")
	}
}

type pageOut2 struct {
	pageOut
	Version string `json:"version"`
	Head    string `json:"head"`
}

func (p *pageOut2) load(t *testing.T, s *server, req map[string]any) {
	t.Helper()
	if err := json.Unmarshal(callHandler(t, s.page, req), p); err != nil {
		t.Fatal(err)
	}
}

// TestSaveMany_AtomicEditCreateDelete: an edit, a create and a delete are one
// commit in one new draft; trunk is untouched.
func TestSaveMany_AtomicEditCreateDelete(t *testing.T) {
	a, old := page("A", "a"), page("Old", "old")
	s, r := wtServer(t, map[string]string{"a.md": a, "old.md": old, "keep.md": page("Keep", "k")})

	newPage := page("Setup", "new")
	out := saveMany(t, s, map[string]any{
		"message":    "Add setup, fix a, drop old",
		"draft_name": "setup work",
		"files": []any{
			map[string]any{"path": "a.md", "body": "a edited\n", "base_version": ver(a)},
			map[string]any{"path": "guides/setup.md", "source": newPage, "base_version": ""},
		},
		"deletes": []any{map[string]any{"path": "old.md", "base_version": ver(old)}},
	})
	if out.Status != "saved" || !out.Created || out.Draft != "setup-work" || out.Commit == "" {
		t.Fatalf("out = %+v", out)
	}
	if r.commitCalls != 1 {
		t.Errorf("commit calls = %d, want 1", r.commitCalls)
	}
	if r.lastReq.DraftName != "setup work" || r.lastReq.Message != "Add setup, fix a, drop old" || len(r.lastReq.Ops) != 3 {
		t.Errorf("request = %+v", r.lastReq)
	}
	d := r.drafts["setup-work"]
	if d["guides/setup.md"] != newPage || d["a.md"] != "---\ntitle: A\n---\na edited\n" {
		t.Errorf("draft = %v", d)
	}
	if _, ok := d["old.md"]; ok {
		t.Error("deleted page still in the draft")
	}
	if r.trunk["a.md"] != a || r.trunk["old.md"] != old || len(r.trunk) != 3 {
		t.Errorf("trunk changed: %v", r.trunk)
	}
	want := map[string]string{"a.md": ver(d["a.md"]), "guides/setup.md": ver(newPage), "old.md": ""}
	for p, v := range want {
		if out.Versions[p] != v {
			t.Errorf("version[%s] = %q, want %q", p, out.Versions[p], v)
		}
	}
	// A second save rides the draft: no new draft.
	out2 := saveMany(t, s, map[string]any{
		"draft": out.Draft, "message": "More",
		"files": []any{map[string]any{"path": "guides/setup.md", "source": page("Setup", "more"), "base_version": ver(newPage)}},
	})
	if out2.Status != "saved" || out2.Created || out2.Draft != out.Draft || len(r.drafts) != 1 {
		t.Errorf("second = %+v drafts=%d", out2, len(r.drafts))
	}
}

// TestSaveMany_StaleWritesNothing: one stale file refuses the whole save as
// data, and no draft appears.
func TestSaveMany_StaleWritesNothing(t *testing.T) {
	a, b := page("A", "a"), page("B", "b")
	s, r := wtServer(t, map[string]string{"a.md": a, "b.md": b})
	older := page("B", "an older b") // a version the client read earlier
	r.blobs[ver(older)] = older
	out := saveMany(t, s, map[string]any{
		"message": "Edit both",
		"files": []any{
			map[string]any{"path": "a.md", "source": page("A", "2"), "base_version": ver(a)},
			map[string]any{"path": "b.md", "source": page("B", "2"), "base_version": ver(older)},
			map[string]any{"path": "c.md", "source": page("C", "new"), "base_version": ""},
		},
	})
	if out.Status != "stale" || len(out.Stale) != 1 {
		t.Fatalf("out = %+v", out)
	}
	st := out.Stale[0]
	if st.Path != "b.md" || st.BaseVersion != ver(older) || st.CurrentVersion != ver(b) {
		t.Errorf("stale = %+v", st)
	}
	if len(r.drafts) != 0 || r.commitCalls != 0 || r.trunk["a.md"] != a {
		t.Errorf("a stale save wrote: drafts=%v calls=%d", r.drafts, r.commitCalls)
	}
	// Creating over an existing page is stale too, naming the current version.
	out = saveMany(t, s, map[string]any{
		"message": "Create a",
		"files":   []any{map[string]any{"path": "a.md", "source": page("A", "x"), "base_version": ""}},
	})
	if out.Status != "stale" || out.Stale[0].CurrentVersion != ver(a) || out.Stale[0].BaseVersion != "" {
		t.Errorf("create over existing = %+v", out)
	}
	// So is deleting a page that changed.
	out = saveMany(t, s, map[string]any{
		"message": "Delete b",
		"deletes": []any{map[string]any{"path": "b.md", "base_version": ver(a)}},
	})
	if out.Status != "stale" || len(r.drafts) != 0 {
		t.Errorf("stale delete = %+v", out)
	}
}

// TestSaveMany_Moved: expect_head is passed through for an existing draft,
// and a mismatch is a moved answer.
func TestSaveMany_Moved(t *testing.T) {
	s, r := wtServer(t, map[string]string{"a.md": page("A", "a")})
	first := saveMany(t, s, map[string]any{
		"message": "First", "files": []any{map[string]any{"path": "a.md", "source": page("A", "1")}},
	})
	out := saveMany(t, s, map[string]any{
		"draft": first.Draft, "expect_head": "some-other-head", "message": "Second",
		"files": []any{map[string]any{"path": "a.md", "source": page("A", "2")}},
	})
	if out.Status != "moved" || out.Head != r.heads[first.Draft] || out.Draft != first.Draft {
		t.Errorf("out = %+v", out)
	}
	if r.drafts[first.Draft]["a.md"] != page("A", "1") {
		t.Error("a moved save wrote")
	}
}

// TestSave_DraftOnlyPage: a page that exists only in a draft is found by
// page, saved by wiki.save and wiki.save_many, and listed in history; trunk
// still doesn't know it.
func TestSave_DraftOnlyPage(t *testing.T) {
	s, r := wtServer(t, map[string]string{"a.md": page("A", "a")})
	created := page("Draft only", "first")
	out := saveMany(t, s, map[string]any{
		"message": "Add a page",
		"files":   []any{map[string]any{"path": "notes/draft-only.md", "source": created, "base_version": ""}},
	})
	draft := out.Draft

	if err := callHandlerErr(t, s.page, map[string]any{"slug": "notes/draft-only"}); err == nil {
		t.Error("trunk served a draft-only page")
	}
	var p pageOut2
	p.load(t, s, map[string]any{"slug": "notes/draft-only", "draft": draft})
	if p.Source != created || p.Version != ver(created) {
		t.Fatalf("draft page = %+v", p)
	}

	// Legacy single-file body save, by slug, with and without a base.
	var saved struct {
		Draft   string `json:"draft"`
		Version string `json:"version"`
		Commit  string `json:"commit"`
	}
	raw := callHandler(t, s.save, map[string]any{
		"slug": "notes/draft-only", "body": "second\n", "draft": draft, "base_version": p.Version,
	})
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	want := page("Draft only", "second")
	if saved.Draft != draft || saved.Version != ver(want) || saved.Commit == "" {
		t.Errorf("saved = %+v", saved)
	}
	if r.drafts[draft]["notes/draft-only.md"] != want {
		t.Errorf("file = %q (front matter must be re-attached)", r.drafts[draft]["notes/draft-only.md"])
	}
	callHandler(t, s.save, map[string]any{"slug": "notes/draft-only", "source": page("Draft only", "third"), "draft": draft})
	if _, ok := r.trunk["notes/draft-only.md"]; ok {
		t.Error("draft-only page reached trunk")
	}
	var h struct {
		History []struct{ Sha string } `json:"history"`
	}
	if err := json.Unmarshal(callHandler(t, s.history, map[string]any{"path": "notes/draft-only.md", "draft": draft}), &h); err != nil || len(h.History) != 1 {
		t.Errorf("history = %+v, %v", h, err)
	}
	if err := callHandlerErr(t, s.history, map[string]any{"path": "notes/nope.md", "draft": draft}); err == nil {
		t.Error("history of a page in neither tree succeeded")
	}
	// Still refused: a page that exists nowhere, with no create base.
	if err := callHandlerErr(t, s.save, map[string]any{"slug": "notes/nope", "source": "x", "draft": draft}); err == nil {
		t.Error("save of a missing draft page succeeded")
	}
}

// TestSave_LegacyStaleIsAnError: a single-file save that sends base_version
// and loses the race is an error (never data a client could read as saved);
// without base_version it is never refused; with base_version "" it creates.
func TestSave_LegacyStaleIsAnError(t *testing.T) {
	a := page("A", "a")
	s, r := wtServer(t, map[string]string{"a.md": a})
	elsewhere := page("A", "elsewhere")
	r.blobs[ver(elsewhere)] = elsewhere
	err := callHandlerErr(t, s.save, map[string]any{
		"slug": "a", "body": "x\n", "base_version": ver(elsewhere),
	})
	var ce *plugin.CodedError
	if !errors.As(err, &ce) || ce.Code != plugin.CodeNotAllowed || !strings.Contains(ce.Message, "changed since it was opened") {
		t.Fatalf("err = %v, want NOT_ALLOWED stale", err)
	}
	// base_version names a blob the store never saw: a plain error.
	if err := callHandlerErr(t, s.save, map[string]any{"slug": "a", "body": "x\n", "base_version": "0000"}); err == nil {
		t.Error("unknown base_version accepted")
	}
	if len(r.drafts) != 0 {
		t.Error("a refused save made a draft")
	}
	callHandler(t, s.save, map[string]any{"slug": "a", "body": "y\n"})
	if len(r.drafts) != 1 {
		t.Errorf("unchecked save drafts = %d", len(r.drafts))
	}
	callHandler(t, s.save, map[string]any{"path": "fresh.md", "source": page("Fresh", "f"), "base_version": ""})
	if len(r.drafts) != 2 {
		t.Errorf("create-form save drafts = %d", len(r.drafts))
	}
}

// TestSaveMany_BodyKeepsFrontMatterOfBase: a body save re-attaches the front
// matter of the file at base_version, byte for byte, and the guards hold.
func TestSaveMany_BodyKeepsFrontMatterOfBase(t *testing.T) {
	file := "---\ntitle: A\nowner: ben@example.com\n---\nold\n"
	s, r := wtServer(t, map[string]string{"a.md": file})
	out := saveMany(t, s, map[string]any{
		"message": "Edit",
		"files":   []any{map[string]any{"path": "a.md", "body": "new\n", "base_version": ver(file)}},
	})
	if got := r.drafts[out.Draft]["a.md"]; got != "---\ntitle: A\nowner: ben@example.com\n---\nnew\n" {
		t.Errorf("file = %q", got)
	}
	// A source without front matter over a page that has it is refused, as before.
	err := callHandlerErr(t, s.saveMany, map[string]any{
		"message": "Edit", "files": []any{map[string]any{"path": "a.md", "source": "bare\n", "base_version": ver(file)}},
	})
	if err == nil || !strings.Contains(err.Error(), "remove_front_matter") {
		t.Errorf("guard err = %v", err)
	}
}

// TestSaveMany_RejectsMalformed: requests that must not reach git.
func TestSaveMany_RejectsMalformed(t *testing.T) {
	a := page("A", "a")
	s, r := wtServer(t, map[string]string{"a.md": a})
	file := func(m map[string]any) []any { return []any{m} }
	for name, req := range map[string]map[string]any{
		"no message":      {"files": file(map[string]any{"path": "a.md", "source": a})},
		"no files":        {"message": "m"},
		"both":            {"message": "m", "files": file(map[string]any{"path": "a.md", "source": a, "body": "b"})},
		"neither":         {"message": "m", "files": file(map[string]any{"path": "a.md"})},
		"empty":           {"message": "m", "files": file(map[string]any{"path": "a.md", "source": " \n"})},
		"same path twice": {"message": "m", "files": file(map[string]any{"path": "a.md", "source": a}), "deletes": file(map[string]any{"path": "a.md"})},
		"escapes":         {"message": "m", "files": file(map[string]any{"path": "../a.md", "source": a, "base_version": ""})},
		"absolute":        {"message": "m", "files": file(map[string]any{"path": "/a.md", "source": a, "base_version": ""})},
		"git dir":         {"message": "m", "files": file(map[string]any{"path": ".git/x.md", "source": a, "base_version": ""})},
		"not a page":      {"message": "m", "files": file(map[string]any{"path": "a.png", "source": a, "base_version": ""})},
		"missing page":    {"message": "m", "files": file(map[string]any{"path": "nope.md", "source": a})},
		"no path":         {"message": "m", "files": file(map[string]any{"source": a})},
	} {
		if err := callHandlerErr(t, s.saveMany, req); err == nil {
			t.Errorf("%s: succeeded, want an error", name)
		}
	}
	if r.commitCalls != 0 {
		t.Errorf("malformed requests reached git %d times", r.commitCalls)
	}
}

// TestSaveMany_ServerBackendUnsupported: a read-only backend says so.
func TestSaveMany_ServerBackendUnsupported(t *testing.T) {
	fs := newFakeSource(map[string]string{"a.md": "1"})
	fs.denyWrite = true
	s := &server{src: fs}
	if err := s.reload(); err != nil {
		t.Fatal(err)
	}
	err := callHandlerErr(t, s.saveMany, map[string]any{
		"message": "m", "files": []any{map[string]any{"path": "a.md", "source": page("A", "x")}},
	})
	if err == nil || !strings.Contains(err.Error(), "git backend") {
		t.Errorf("err = %v", err)
	}
}

// TestPagePath: file names from titles, with collisions in trunk and draft.
func TestPagePath(t *testing.T) {
	s, _ := wtServer(t, map[string]string{
		"guides/getting-started.md": page("G", "g"),
		"guides/faq/_index.md":      page("FAQ", "f"),
		"Guides/Setup.md":           page("S", "s"),
		"guides/slides.ss":          page("Slides", "# One"),
	})
	draft := saveMany(t, s, map[string]any{
		"message": "Add one",
		"files":   []any{map[string]any{"path": "guides/only-in-draft.md", "source": page("D", "d"), "base_version": ""}},
	}).Draft

	type res struct{ Path, Slug string }
	get := func(req map[string]any) res {
		var r res
		if err := json.Unmarshal(callHandler(t, s.pagePath, req), &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, tc := range []struct {
		req  map[string]any
		path string
		slug string
	}{
		{map[string]any{"folder": "guides", "title": "Q&A notes"}, "guides/qa-notes.md", "guides/qa-notes"},
		{map[string]any{"title": "Ünïcode Title"}, "ünïcode-title.md", "ünïcode-title"},
		{map[string]any{"folder": "guides/", "title": "Getting Started!"}, "guides/getting-started-2.md", "guides/getting-started-2"},
		{map[string]any{"folder": "guides", "title": "FAQ"}, "guides/faq-2.md", "guides/faq-2"},
		{map[string]any{"folder": "Guides", "title": "setup"}, "Guides/setup-2.md", "Guides/setup-2"},
		{map[string]any{"folder": "guides", "title": "Only in draft"}, "guides/only-in-draft.md", "guides/only-in-draft"},
		{map[string]any{"folder": "guides", "title": "Only in draft", "draft": draft}, "guides/only-in-draft-2.md", "guides/only-in-draft-2"},
		{map[string]any{"folder": "guides", "title": "Billing & Refunds", "folder_page": true}, "guides/billing-refunds/_index.md", "guides/billing-refunds/_index"},
		{map[string]any{"folder": "guides", "title": "Getting started", "folder_page": true}, "guides/getting-started-2/_index.md", "guides/getting-started-2/_index"},
		{map[string]any{"title": "100% 日本語"}, "100-日本語.md", "100-日本語"},
		{map[string]any{"folder": "guides", "title": "Harbour tour", "deck": true}, "guides/harbour-tour.ss", "guides/harbour-tour.ss"},
		{map[string]any{"folder": "guides", "title": "Harbour tour", "deck": true, "folder_page": true}, "guides/harbour-tour/_index.ss", "guides/harbour-tour/_index.ss"},
		{map[string]any{"folder": "guides", "title": "Getting started", "deck": true}, "guides/getting-started-2.ss", "guides/getting-started-2.ss"},
		{map[string]any{"folder": "guides", "title": "Slides"}, "guides/slides-2.md", "guides/slides-2"},
	} {
		if got := get(tc.req); got.Path != tc.path || got.Slug != tc.slug {
			t.Errorf("%v = %+v, want %s", tc.req, got, tc.path)
		}
	}
	for name, req := range map[string]map[string]any{
		"no title":  {"folder": "guides"},
		"blank":     {"title": "  "},
		"escapes":   {"folder": "../x", "title": "t"},
		"dot dir":   {"folder": "a/./b", "title": "t"},
		"backslash": {"folder": "a\\b", "title": "t"},
		"bad draft": {"title": "t", "draft": "no-such-draft"},
	} {
		if err := callHandlerErr(t, s.pagePath, req); err == nil {
			t.Errorf("%s: succeeded", name)
		}
	}
	// The returned path really is free: saving it as a create is accepted.
	p := get(map[string]any{"folder": "guides", "title": "Getting Started"})
	out := saveMany(t, s, map[string]any{
		"message": "Add it", "draft": draft,
		"files": []any{map[string]any{"path": p.Path, "source": page("Getting Started", "x"), "base_version": ""}},
	})
	if out.Status != "saved" {
		t.Errorf("create at page_path = %+v", out)
	}
}
