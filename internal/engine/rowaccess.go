package engine

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// RowAccessDeps carries what the _access field needs beyond the
// builder's DataSource and permission engine: the WriteScope anchor
// (so _access authorizes at the same target paths as the write path)
// and the role-holder lookup the ticket-move rules use. It is nil in
// builds without a write scope; _access then decides unanchored, like
// a nil WriteScope on the write path. The engine's Config wires it
// from the same values the permission hooks get.
type RowAccessDeps struct {
	Scope       WriteScope
	RoleHolders RoleHolderFunc
}

func (d *RowAccessDeps) scope() WriteScope {
	if d == nil {
		return nil
	}
	return d.Scope
}

func (d *RowAccessDeps) roleHolders() RoleHolderFunc {
	if d == nil {
		return nil
	}
	return d.RoleHolders
}

var rowAccessType = graphql.NewObject(graphql.ObjectConfig{
	Name:        "RowAccess",
	Description: "What the caller may change on one row as it is stored now: writable update-input fields, delete, and ticket move targets.",
	Fields: graphql.FieldsThunk(func() graphql.Fields {
		// The three sub-fields resolve through the rowAccessResolver the
		// _access field returns, so each is computed only when selected.
		return graphql.Fields{
			"writable": &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.String))), Resolve: func(p graphql.ResolveParams) (any, error) {
				r, ok := p.Source.(*rowAccessResolver)
				if !ok {
					return nil, fmt.Errorf("engine: RowAccess.writable: source is %T, not rowAccessResolver", p.Source)
				}
				return r.computeWritable()
			}},
			"delete": &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean), Resolve: func(p graphql.ResolveParams) (any, error) {
				r, ok := p.Source.(*rowAccessResolver)
				if !ok {
					return nil, fmt.Errorf("engine: RowAccess.delete: source is %T, not rowAccessResolver", p.Source)
				}
				return r.computeDelete()
			}},
			"moves": &graphql.Field{Type: graphql.NewNonNull(graphql.NewList(graphql.NewNonNull(graphql.ID))), Resolve: func(p graphql.ResolveParams) (any, error) {
				r, ok := p.Source.(*rowAccessResolver)
				if !ok {
					return nil, fmt.Errorf("engine: RowAccess.moves: source is %T, not rowAccessResolver", p.Source)
				}
				return r.computeMoves()
			}},
		}
	}),
})

// accessDecisionCache memoises the recording-free decisions _access
// needs for one request: the unconditional answer for a
// (table, action, target path) triple and, when rules are conditional,
// the answer for a (table, action, target path, stored row, patch)
// pair. The permissions engine already caches resolved rule sets, so
// what this adds is skipping repeated TargetPaths lookups, row reads
// and condition builds for rows of one group in one list. It never
// caches across requests: a fresh cache is installed per document, so
// a row's answer always reflects the row as stored at read time.
type accessDecisionCache struct {
	mu       sync.Mutex
	plain    map[string]bool
	plainErr map[string]error
	rows     map[string]bool
	rowsErr  map[string]error
	paths    map[string][]string
	pathsErr map[string]error
	// conditional records, per (table, action), whether any resolved
	// rule is conditional, so an unconditional action can use the
	// plain decision for every row without reading the stored row.
	conditional map[string]bool
}

func newAccessDecisionCache() *accessDecisionCache {
	return &accessDecisionCache{
		plain:       map[string]bool{},
		plainErr:    map[string]error{},
		rows:        map[string]bool{},
		rowsErr:     map[string]error{},
		paths:       map[string][]string{},
		pathsErr:    map[string]error{},
		conditional: map[string]bool{},
	}
}

// accessState is the per-request state _access needs: the decision
// cache and the caller's group memo. It is held by the request's
// context values, so it is garbage-collected with the request and
// never keyed by a pointer address (which could be reused).
type accessState struct {
	cache *accessDecisionCache
	// groups is nil when the request context already carries a
	// groupMemo (Engine.execute installs one for read-only documents);
	// accessGroups falls back to the context's memo in that case.
	groups *groupMemo
}

type accessStateKey struct{}

func accessStateFrom(ctx context.Context) *accessState {
	if s, ok := ctx.Value(accessStateKey{}).(*accessState); ok && s != nil {
		return s
	}
	return nil
}

func accessCacheFrom(ctx context.Context) *accessDecisionCache {
	if s := accessStateFrom(ctx); s != nil {
		return s.cache
	}
	return nil
}

// withAccessState installs fresh per-request state. When ctx already
// carries a group memo it is reused; otherwise a dedicated group memo
// is installed so repeated row resolutions share one lookup. The
// state is reachable only through the returned context.
func withAccessState(ctx context.Context) context.Context {
	if accessStateFrom(ctx) != nil {
		return ctx
	}
	st := &accessState{cache: newAccessDecisionCache()}
	if _, ok := ctx.Value(groupMemoKey{}).(*groupMemo); !ok {
		st.groups = &groupMemo{}
	}
	return context.WithValue(ctx, accessStateKey{}, st)
}

// installAccessState returns ctx carrying st, attaching a group memo
// to the context when one is not already present (the state's own
// group memo, shared with the other rows of the document).
func installAccessState(ctx context.Context, st *accessState) context.Context {
	out := context.WithValue(ctx, accessStateKey{}, st)
	if _, ok := ctx.Value(groupMemoKey{}).(*groupMemo); !ok && st.groups != nil {
		out = context.WithValue(out, groupMemoKey{}, st.groups)
	}
	return out
}

// accessStatesByParent shares one accessState across sibling _access
// resolvers of one document run through graphql.Do directly: each
// row's parent resolver derives its context from the same parent
// context, so the state's identity is that context object's address.
// The entry is removed by a finalizer on the state itself: when the
// request ends and the state becomes unreachable, the finalizer
// drops the registry entry, so the registry does not leak and an
// address recycled after the request cannot alias a live request's
// state (the entry is gone before the address can be reused for a
// new request's parent). A non-pointer context (context.Background/
// TODO) has no address to key on, so it gets a fresh state per row —
// still correct, just uncached across rows.
var accessStatesByParent sync.Map // uintptr (context object address) -> *accessState

func accessStateForParent(parent context.Context) *accessState {
	if parent == nil {
		return &accessState{cache: newAccessDecisionCache()}
	}
	v := reflect.ValueOf(parent)
	if v.Kind() != reflect.Pointer || v.IsNil() {
		return &accessState{cache: newAccessDecisionCache()}
	}
	addr := v.Pointer()
	if got, ok := accessStatesByParent.Load(addr); ok {
		return got.(*accessState)
	}
	st := &accessState{cache: newAccessDecisionCache()}
	actual, loaded := accessStatesByParent.LoadOrStore(addr, st)
	if loaded {
		return actual.(*accessState)
	}
	// Drop the entry when the state dies. The finalizer runs on
	// the state, so the registry never keeps a request alive; it
	// captures only the address, never the state.
	runtime.SetFinalizer(st, func(_ *accessState) {
		accessStatesByParent.Delete(addr)
	})
	return st
}

func withAccessCache(ctx context.Context) context.Context {
	return withAccessState(ctx)
}

// contextHead returns the root of the context chain rooted at ctx:
// the first context whose parent is not itself a context.WithValue
// chain. It uses reflection on the concrete context.WithValue type,
// which the standard library does not expose, so it falls back to
// ctx itself when the chain cannot be walked — still safe, just
// unshared. The head's own concrete allocation is what
// accessStateForParent keys on.
func contextHead(ctx context.Context) (context.Context, bool) {
	seen := map[uintptr]bool{}
	for {
		v := reflect.ValueOf(ctx)
		if v.Kind() != reflect.Pointer || v.IsNil() {
			return ctx, false
		}
		addr := v.Pointer()
		if seen[addr] {
			return ctx, false
		}
		seen[addr] = true
		if v.Type().PkgPath() != "context" || v.Type().Name() != "valueCtx" {
			return ctx, true
		}
		f := v.Elem().Field(0) // embedded Context
		if f.Kind() != reflect.Interface || f.IsNil() {
			return ctx, false
		}
		pctx, ok := f.Interface().(context.Context)
		if !ok {
			return ctx, false
		}
		ctx = pctx
	}
}

// accessCacheFor returns ctx with per-request access state, sharing one
// decision cache and one group memo across every row field of a
// document run through graphql.Do directly (no Engine.execute to
// install one). When ctx already carries state (Engine.execute) it is
// reused; otherwise the state is shared by all rows whose parent
// resolver derived from the same parent context, and distinct
// requests never share.
func accessCacheFor(ctx context.Context) context.Context {
	if accessStateFrom(ctx) != nil {
		return ctx
	}
	// Sibling rows all derive from the same root context through
	// the context.WithValue chain graphql.Do builds, so they all
	// reach the same context.Value head. Walk the chain to its
	// head — the first context whose parent has no further
	// context value — and key the shared state on that head.
	// Engine.execute installs state on the head, so it short-circuits
	// above; direct graphql.Do callers get one state per head.
	if head, ok := contextHead(ctx); ok {
		st := accessStateForParent(head)
		if _, ok := head.Value(groupMemoKey{}).(*groupMemo); !ok && st.groups == nil {
			st.groups = &groupMemo{}
		}
		return installAccessState(ctx, st)
	}
	return withAccessState(ctx)
}

// authorizeWriteDecisionCached is authorizeWriteDecision through the
// request's accessDecisionCache when one is installed; without one it
// is authorizeWriteDecision itself. The row's group_id (from the
// parent row the resolver already has) keys the anchor cache, so
// rows of one group cost one TargetPaths call per patch shape.
func authorizeWriteDecisionCached(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any) (bool, error) {
	c := accessCacheFrom(ctx)
	if c == nil {
		return authorizeWriteDecision(ctx, eng, scope, ds, t, action, kind, id, values)
	}
	return c.authorizeWrite(ctx, eng, scope, ds, t, action, kind, id, values)
}

// authorizeWriteDecisionCachedForRow is authorizeWriteDecisionCached
// with the row's group_id for the anchor cache.
func authorizeWriteDecisionCachedForRow(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any, groupID any) (bool, error) {
	c := accessCacheFrom(ctx)
	if c == nil {
		return authorizeWriteDecision(ctx, eng, scope, ds, t, action, kind, id, values)
	}
	return c.authorizeWriteForRow(ctx, eng, scope, ds, t, action, kind, id, values, groupID)
}

// cachedTargetPaths returns the WriteScope anchor for this write
// through the request cache. The anchor depends only on the row's
// group (and the patch's group_id when the patch sets one), so rows
// of one group cost one TargetPaths call per distinct patch shape,
// not one per row. Callers pass the group they already know — the
// stored row's group_id when the decision read the row, else the
// patch's group_id; a nil group means the anchor is not cached for
// this row, and errors are never cached.
func (c *accessDecisionCache) cachedTargetPaths(ctx context.Context, scope WriteScope, ds DataSource, t ir.TableDef, id any, values map[string]any, groupID any) ([]string, error) {
	key := t.Name + "\x00" + fmt.Sprint(groupID) + "\x00" + patchKey(values)
	if groupID != nil {
		c.mu.Lock()
		if paths, seen := c.paths[key]; seen {
			err := c.pathsErr[key]
			c.mu.Unlock()
			return paths, err
		}
		c.mu.Unlock()
	}
	paths, err := scope.TargetPaths(ctx, strings.ToLower(t.Name), id, values)
	if err != nil || groupID == nil {
		return paths, err
	}
	c.mu.Lock()
	c.paths[key], c.pathsErr[key] = paths, err
	c.mu.Unlock()
	return paths, err
}

// storedGroupID returns the group a write anchors at for the
// anchor cache key: the patch's group_id when the patch sets one,
// else the stored row's group_id. It does not read the row — the
// decision reads it for conditional rules — so a nil return means
// the anchor is not cached for this row.
func storedGroupID(_ DataSource, _ ir.TableDef, _ any, values map[string]any) any {
	if g, ok := values["group_id"]; ok && g != nil {
		return g
	}
	return nil
}

func patchKey(values map[string]any) string {
	if len(values) == 0 {
		return ""
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+fmt.Sprint(values[k]))
	}
	return strings.Join(parts, ",")
}

func (c *accessDecisionCache) authorizeWriteForRow(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any, groupID any) (bool, error) {
	return c.authorizeWriteWithGroup(ctx, eng, scope, ds, t, action, kind, id, values, groupID)
}

func (c *accessDecisionCache) authorizeWrite(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any) (bool, error) {
	return c.authorizeWriteWithGroup(ctx, eng, scope, ds, t, action, kind, id, values, storedGroupID(ds, t, id, values))
}

func (c *accessDecisionCache) authorizeWriteWithGroup(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any, groupID any) (bool, error) {
	// A plain (row-less) decision depends only on (table, action,
	// target path) — with no WriteScope the path is always "", with
	// one it is the anchor for the row's group. Unconditional rows
	// of one group therefore decide once per (table, action, path).
	if len(values) == 0 && !c.isConditional(ctx, eng, t, action) {
		key := t.Name + "\x00" + action + "\x00" + kind
		if scope == nil {
			c.mu.Lock()
			if ok, seen := c.plain[key]; seen {
				err := c.plainErr[key]
				c.mu.Unlock()
				return ok, err
			}
			c.mu.Unlock()
			ok, err := authorizeWriteDecision(ctx, eng, scope, ds, t, action, kind, id, values)
			c.mu.Lock()
			c.plain[key], c.plainErr[key] = ok, err
			c.mu.Unlock()
			return ok, err
		}
		paths, err := c.cachedTargetPaths(ctx, scope, ds, t, id, values, groupID)
		if err != nil {
			return false, err
		}
		if len(paths) == 0 {
			// Unanchored: the table-level check, same for every row.
			c.mu.Lock()
			if ok, seen := c.plain[key]; seen {
				err := c.plainErr[key]
				c.mu.Unlock()
				return ok, err
			}
			c.mu.Unlock()
			ok, err := authorizeWriteDecision(ctx, eng, scope, ds, t, action, kind, id, values)
			c.mu.Lock()
			c.plain[key], c.plainErr[key] = ok, err
			c.mu.Unlock()
			return ok, err
		}
		// A conditional rule anchored only at one of these paths is
		// invisible to the empty-path probe above; check each path
		// before reusing a plain decision.
		cond := false
		for _, p := range paths {
			if c.isConditionalAt(ctx, eng, t, action, p) {
				cond = true
				break
			}
		}
		if !cond {
			// Anchored: decide once per (table, action, path set).
			pathKey := key + "\x00" + strings.Join(paths, "\x01")
			c.mu.Lock()
			if ok, seen := c.plain[pathKey]; seen {
				err := c.plainErr[pathKey]
				c.mu.Unlock()
				return ok, err
			}
			c.mu.Unlock()
			ok, err := c.decideAtPaths(ctx, eng, ds, t, action, kind, id, values, paths)
			c.mu.Lock()
			c.plain[pathKey], c.plainErr[pathKey] = ok, err
			c.mu.Unlock()
			return ok, err
		}
		// Conditional at a path: fall through to the stored-row
		// decision below, which judges the stored row.
	}
	if ds != nil && id != nil {
		// Unconditional decisions need no stored row: with a scope
		// the anchor is cached, and with no scope the empty-path
		// probe already settled it. A row read is needed only when
		// a rule is conditional at the anchor (or, with no scope,
		// at the empty path).
		needRow := false
		if scope == nil {
			needRow = c.isConditional(ctx, eng, t, action)
		} else if paths, err := c.cachedTargetPaths(ctx, scope, ds, t, id, values, groupID); err == nil {
			for _, p := range paths {
				if c.isConditionalAt(ctx, eng, t, action, p) {
					needRow = true
					break
				}
			}
		}
		if !needRow {
			return c.decideUnconditional(ctx, eng, scope, ds, t, action, kind, id, values, groupID)
		}
		stored, err := ds.GetByID(ctx, t, AllColumns(t), id)
		if err == nil && stored != nil {
			// The answer depends on the stored row and the patch
			// when rules are conditional; keying on both keeps
			// rows of one group deciding once each, and every
			// (stored row, patch) deciding once.
			key := kind + "\x00" + accessDecisionKey(t, action, stored, values)
			c.mu.Lock()
			if ok, seen := c.rows[key]; seen {
				err := c.rowsErr[key]
				c.mu.Unlock()
				return ok, err
			}
			c.mu.Unlock()
			ok, err := c.decideWithStored(ctx, eng, scope, ds, t, action, kind, id, stored, values)
			c.mu.Lock()
			c.rows[key], c.rowsErr[key] = ok, err
			c.mu.Unlock()
			return ok, err
		}
	}
	return authorizeWriteDecision(ctx, eng, scope, ds, t, action, kind, id, values)
}

// decideUnconditional is the row-less decision for a patch when no
// rule is conditional at any anchor: TargetPaths through the cache
// (so one group costs one lookup) and authorizeDecision with no
// rows, keyed by the anchor paths so rows of one group decide once.
func (c *accessDecisionCache) decideUnconditional(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any, groupID any) (bool, error) {
	if scope == nil {
		rows, err := conditionRowsFor(ctx, eng, ds, t, action, kind, id, values)
		if err != nil {
			return false, err
		}
		return authorizeDecision(ctx, eng, action, t.Name, "", rows)
	}
	paths, err := c.cachedTargetPaths(ctx, scope, ds, t, id, values, groupID)
	if err != nil {
		return false, err
	}
	return c.decideAtPaths(ctx, eng, ds, t, action, kind, id, values, paths)
}

// decideAtPaths is the row-less decision at explicit anchor paths,
// skipping TargetPaths (already cached) and row reads for
// unconditional rules.
func (c *accessDecisionCache) decideAtPaths(ctx context.Context, eng *permissions.Engine, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any, paths []string) (bool, error) {
	if len(paths) == 0 {
		rows, err := conditionRowsFor(ctx, eng, ds, t, action, kind, id, values)
		if err != nil {
			return false, err
		}
		return authorizeDecision(ctx, eng, action, t.Name, "", rows)
	}
	for _, p := range paths {
		rows, err := conditionRowsForPath(ctx, eng, ds, t, action, kind, p, id, values)
		if err != nil {
			return false, err
		}
		ok, err := authorizeDecision(ctx, eng, action, t.Name, p, rows)
		if err != nil || !ok {
			return ok, err
		}
	}
	return true, nil
}

// decideWithStored decides at the anchor paths for the stored row,
// resolving TargetPaths through the cache and judging conditional
// rules against the stored row this call already read.
func (c *accessDecisionCache) decideWithStored(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, action, kind string, id any, stored map[string]any, values map[string]any) (bool, error) {
	if scope == nil {
		rows, err := conditionRowsFor(ctx, eng, ds, t, action, kind, id, values)
		if err != nil {
			return false, err
		}
		return authorizeDecision(ctx, eng, action, t.Name, "", rows)
	}
	paths, err := c.cachedTargetPaths(ctx, scope, ds, t, id, values, stored["group_id"])
	if err != nil {
		return false, err
	}
	if len(paths) == 0 {
		rows, err := conditionRowsFor(ctx, eng, ds, t, action, kind, id, values)
		if err != nil {
			return false, err
		}
		return authorizeDecision(ctx, eng, action, t.Name, "", rows)
	}
	for _, p := range paths {
		ok, err := c.decideConditionalAt(ctx, eng, t, action, kind, p, stored, values)
		if err != nil || !ok {
			return ok, err
		}
	}
	return true, nil
}

// decideConditionalAt is the per-path decision, using the stored row
// this call already read instead of re-reading it per path.
func (c *accessDecisionCache) decideConditionalAt(ctx context.Context, eng *permissions.Engine, t ir.TableDef, action, kind, targetPath string, stored map[string]any, values map[string]any) (bool, error) {
	u, _ := auth.UserFromContext(ctx)
	req := permissions.Request{
		UserID:       u.ID,
		ResourceType: strings.ToLower(t.Name),
		Action:       action,
		TargetPath:   targetPath,
		ActorKind:    u.Kind,
	}
	need, err := eng.HasConditionalRules(ctx, req)
	if err != nil {
		return false, err
	}
	var rows []map[string]any
	if need {
		switch kind {
		case "delete":
			rows = []map[string]any{stored}
		default:
			patched := make(map[string]any, len(stored)+len(values))
			for k, v := range stored {
				patched[k] = v
			}
			for k, v := range values {
				patched[k] = v
			}
			rows = []map[string]any{stored, patched}
		}
	}
	return authorizeDecision(ctx, eng, action, t.Name, targetPath, rows)
}

// isConditional reports, once per (table, action) per request,
// whether the resolved rules for the action carry a condition at the
// empty target path. The permissions engine caches the resolved
// rule sets, so this is one engine lookup per triple, not one per row.
func (c *accessDecisionCache) isConditional(ctx context.Context, eng *permissions.Engine, t ir.TableDef, action string) bool {
	return c.isConditionalAt(ctx, eng, t, action, "")
}

// isConditionalAt is isConditional at an explicit target path, keyed
// by (table, action, path) so a conditional rule anchored only at a
// specific group is not missed by the empty-path probe.
func (c *accessDecisionCache) isConditionalAt(ctx context.Context, eng *permissions.Engine, t ir.TableDef, action, targetPath string) bool {
	key := t.Name + "\x00" + action + "\x00" + targetPath
	c.mu.Lock()
	if v, seen := c.conditional[key]; seen {
		c.mu.Unlock()
		return v
	}
	c.mu.Unlock()
	u, _ := auth.UserFromContext(ctx)
	need, err := eng.HasConditionalRules(ctx, permissions.Request{UserID: u.ID, ResourceType: strings.ToLower(t.Name), Action: action, TargetPath: targetPath, ActorKind: u.Kind})
	if err != nil {
		need = true // fail closed: decide per stored row
	}
	c.mu.Lock()
	c.conditional[key] = need
	c.mu.Unlock()
	return need
}

// accessDecisionKey names one conditional decision: the table, the
// action, and the stored row and patch values, with map keys sorted so
// the key is stable. Only string-form values are distinguished, which
// is enough for the row fields permission conditions read.
func accessDecisionKey(t ir.TableDef, action string, stored, values map[string]any) string {
	parts := []string{t.Name, action}
	keys := make([]string, 0, len(stored))
	for k := range stored {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, k+"="+fmt.Sprint(stored[k]))
	}
	keys = keys[:0]
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		parts = append(parts, "patch:"+k+"="+fmt.Sprint(values[k]))
	}
	return fmt.Sprint(parts)
}

// rowAccessField builds the _access field of one row type. The
// resolver answers for the caller of the request, from the row map the
// parent resolver returned. Each of the three sub-fields is computed
// only when the query selects it; each computation runs the write
// path's own recording-free decisions (authorizeWriteDecision,
// decideTicketUpdate, decideTicketMove) and writes nothing.
func (b *schemaBuilder) rowAccessField(t ir.TableDef) *graphql.Field {
	return &graphql.Field{
		Type: graphql.NewNonNull(rowAccessType),
		Resolve: func(p graphql.ResolveParams) (any, error) {
			row, ok := p.Source.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("engine: _access: source is %T, not row map", p.Source)
			}
			id, _ := row["id"]
			return &rowAccessResolver{ctx: accessCacheFor(p.Context), b: b, t: t, row: row, id: id}, nil
		},
	}
}

// rowAccessResolver resolves one RowAccess object for one row. The
// three sub-fields are computed lazily and cached for the life of the
// object, so a query selecting all three pays each decision once.
type rowAccessResolver struct {
	ctx context.Context
	b   *schemaBuilder
	t   ir.TableDef
	row map[string]any
	id  any

	writableCache []any
	writableDone  bool
	deleteCache   bool
	deleteDone    bool
	movesCache    []any
	movesDone     bool
}

func (r *rowAccessResolver) computeWritable() ([]any, error) {
	if r.writableDone {
		return r.writableCache, nil
	}
	out, err := r.writable()
	r.writableCache, r.writableDone = out, true
	return out, err
}

func (r *rowAccessResolver) computeDelete() (bool, error) {
	if r.deleteDone {
		return r.deleteCache, nil
	}
	ok, err := r.delete()
	r.deleteCache, r.deleteDone = ok, true
	return ok, err
}

func (r *rowAccessResolver) computeMoves() ([]any, error) {
	if r.movesDone {
		return r.movesCache, nil
	}
	out, err := r.moves()
	r.movesCache, r.movesDone = out, true
	return out, err
}

// writable lists the update-input field names the caller may change
// on this row: for each column of the update input, an update of that
// one field to a different valid value would be allowed — the column's
// action granted at the row's group against the stored row, the row in
// the caller's Visible set, and no hook refusing the column. stateId
// is listed exactly when moves is not empty.
func (r *rowAccessResolver) writable() ([]any, error) {
	if !r.visible() {
		return []any{}, nil
	}
	if r.b.perms == nil {
		return []any{}, nil
	}
	var out []any
	for _, f := range updateInputColumns(r.t) {
		ok, err := r.columnWritable(f)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, fieldGQLName(f.Name))
		}
	}
	if out == nil {
		out = []any{}
	}
	return out, nil
}

// delete reports whether a delete of this row would be allowed.
func (r *rowAccessResolver) delete() (bool, error) {
	if !r.visible() {
		return false, nil
	}
	if r.b.perms == nil || r.b.ds == nil {
		return false, nil
	}
	ok, err := authorizeWriteDecisionCachedForRow(r.ctx, r.b.perms, r.b.rowAccessDeps.scope(), r.b.ds, r.t, permissions.ActionDelete, "delete", r.id, nil, r.row["group_id"])
	if err != nil {
		return false, nil // fail closed: a check error refuses, like the write path errors
	}
	return ok, nil
}

// moves lists the workflow state ids this ticket may be moved to now:
// the targets whose stateId update passes every move rule and the
// transition permission. Non-tickets have no moves.
func (r *rowAccessResolver) moves() ([]any, error) {
	if !isTicketUpdateTable(r.t) || r.b.ds == nil || r.b.perms == nil {
		return []any{}, nil
	}
	ws, ok := r.b.s.Tables["WorkflowStates"]
	if !ok {
		return []any{}, nil
	}
	states, err := r.b.ds.List(r.ctx, ws, []string{"id"}, ListOptions{})
	if err != nil {
		return nil, err
	}
	var out []any
	for _, st := range states {
		targetID := canonicalTicketValue(st["id"])
		if targetID == "" || targetID == canonicalTicketValue(r.row["state_id"]) {
			continue
		}
		if r.moveAllowed(targetID) {
			out = append(out, targetID)
		}
	}
	if out == nil {
		out = []any{}
	}
	return out, nil
}

// moveAllowed reports whether moving this row to targetID would pass
// the transition permission and every move rule.
func (r *rowAccessResolver) moveAllowed(targetID string) bool {
	if !r.visible() {
		return false
	}
	flatKind := ""
	if k, ok := r.b.ticketKinds[r.t.Name]; ok {
		flatKind = k.Value
	} else if r.t.Name == ir.TicketAnchorTable {
		flatKind = "ticket"
	}
	flatKinds := map[string]string{}
	for name, k := range r.b.ticketKinds {
		flatKinds[name] = k.Value
	}
	stored := r.row
	if r.b.ds != nil && r.id != nil {
		if row, err := r.b.ds.GetByID(r.ctx, r.t, AllColumns(r.t), r.id); err == nil && row != nil {
			stored = row
		}
	}
	patch := map[string]any{"state_id": targetID}
	if _, _, err := decideTicketMove(r.ctx, r.b.s, r.b.ds, r.b.rowAccessDeps.roleHolders(), r.t, flatKind, flatKinds, r.id, stored, patch); err != nil {
		return false
	}
	if !decideTicketUpdateWithStored(r.ctx, r.b.perms, r.b.rowAccessDeps.scope(), r.b.ds, r.t, r.id, patch, stored) {
		return false
	}
	return true
}

// columnWritable reports whether changing f alone to a different value
// would be allowed. A "different valid value" is picked per type; the
// column's hook refusals are judged against the stored row.
func (r *rowAccessResolver) columnWritable(f ir.FieldDef) (bool, error) {
	if f.Name == "state_id" {
		moves, err := r.computeMoves()
		return len(moves) > 0, err
	}
	// parent_id is a reparent, not a plain column write: the probe
	// value is the nil UUID, which is not a row, so planReparent
	// refuses it ("parent not found") — the same refusal the real
	// mutation gives. Only a reparent under a real row would be
	// allowed, and no probe can pick one generically, so the report
	// refuses parent_id exactly as the write path refuses the probe.
	if f.Name == "parent_id" {
		return false, nil
	}
	if hookRefusesColumn(r.ctx, r.t, f, r.row) {
		return false, nil
	}
	patch := map[string]any{f.Name: probeValue(f, r.row[f.Name])}
	if isTicketUpdateTable(r.t) {
		return decideTicketUpdateWithStored(r.ctx, r.b.perms, r.b.rowAccessDeps.scope(), r.b.ds, r.t, r.id, patch, r.row), nil
	}
	ok, err := authorizeWriteDecisionCachedForRow(r.ctx, r.b.perms, r.b.rowAccessDeps.scope(), r.b.ds, r.t, permissions.ActionWrite, "update", r.id, patch, r.row["group_id"])
	if err != nil {
		return false, nil
	}
	return ok, nil
}

// visible reports whether the row is in the caller's Visible set: for
// @scoped tables its group_id is in the resolver's Visible set; for
// @personal tables the row's owner column is the caller. With no
// resolver wired scoping is inert and every row is visible, as on the
// write path. A resolver error fails closed.
func (r *rowAccessResolver) visible() bool {
	t := r.t
	if t.Directives.Personal != "" {
		if isPersonalBypass(r.ctx) {
			return true
		}
		u, ok := auth.UserFromContext(r.ctx)
		if !ok || u.ID == "" {
			return false
		}
		return ownerIDString(r.row[t.Directives.Personal]) == u.ID
	}
	if !t.Directives.Scoped || r.b.groups == nil {
		return true
	}
	gid, ok := r.row["group_id"]
	if !ok && r.b.ds != nil && r.id != nil {
		if row, err := r.b.ds.GetByID(r.ctx, t, []string{"group_id"}, r.id); err == nil && row != nil {
			gid, ok = row["group_id"]
		}
	}
	if !ok {
		return false
	}
	set, err := accessGroups(r.ctx, r.b)
	if err != nil {
		return false
	}
	return contains(set.Visible, groupIDString(gid))
}

// accessGroups resolves the caller's GroupSet for _access through the
// builder's resolver, reusing the request's group memo when the
// request came through Engine.execute (which installs one for
// read-only documents). The memo makes a list of rows cost one
// membership lookup, not one per row.
func accessGroups(ctx context.Context, b *schemaBuilder) (GroupSet, error) {
	if b.groups == nil {
		return GroupSet{}, nil
	}
	return memoGroups(accessGroupsMemoed(b.groups))(ctx)
}

// accessGroupsMemoed wraps a GroupResolver so repeated calls under the
// same request context share one lookup. _access always installs
// accessState (with a group memo) via accessCacheFor before resolving
// sub-fields, so a memo is present by the time this runs; without one
// the resolver runs directly.
func accessGroupsMemoed(resolve GroupResolver) GroupResolver {
	return func(ctx context.Context) (GroupSet, error) {
		if _, ok := ctx.Value(groupMemoKey{}).(*groupMemo); ok {
			return resolve(ctx) // memoGroups already wraps this
		}
		return resolve(ctx)
	}
}

// updateInputColumns lists the columns the update input carries, in
// DSL order: every column except the primary key, hidden columns,
// auto-managed ltree paths and engine-stamped ticket columns.
func updateInputColumns(t ir.TableDef) []ir.FieldDef {
	var out []ir.FieldDef
	for i := range t.Fields {
		f := &t.Fields[i]
		if (f.PrimaryKey && !f.IsTimeAnchor) || f.Hidden || isAutoManagedLtreePath(t, *f) || isEngineStampedTicketColumn(t, *f) {
			continue
		}
		out = append(out, *f)
	}
	return out
}

// probeValue returns a value different from stored and valid for the
// column's type, so a one-field update to it counts as a change.
// String and enum columns get a marker the stored value never equals;
// uuid columns a fresh zero id; booleans flip; numbers tick by one.
func probeValue(f ir.FieldDef, stored any) any {
	switch f.Type.Base {
	case "bool":
		b, _ := stored.(bool)
		return !b
	case "int", "bigint":
		return toInt64(stored) + 1
	case "float", "numeric":
		return float64(1)
	case "uuid":
		return "00000000-0000-0000-0000-000000000000"
	case "timestamptz":
		return "2000-01-01T00:00:00Z"
	case "ltree":
		return "__rowaccess_probe__"
	default:
		return "__rowaccess_probe__"
	}
}

// hookRefusesColumn reports whether a hook refuses changing f on this
// stored row for every caller or for this caller: the @personal owner
// column, a server-written column, and an external comment's frozen
// columns. It mirrors the write path's refusals without running the
// hooks (which would stamp and record).
func hookRefusesColumn(ctx context.Context, t ir.TableDef, f ir.FieldDef, row map[string]any) bool {
	if col := t.Directives.Personal; col != "" && f.Name == col && !isPersonalBypass(ctx) {
		return true
	}
	if isServerWrittenColumn(t, f) {
		return true
	}
	if t.Name == commentsTable && f.Name != "resolution" {
		for _, c := range externalImmutableColumns {
			if c == f.Name && fmt.Sprint(row["audience"]) == audienceExternal {
				return true
			}
		}
	}
	return false
}

// isServerWrittenColumn reports whether the write path refuses a
// client write naming f: GroupRoles template/origin, WebApps
// live_version_id, WebAppVersions published_at.
func isServerWrittenColumn(t ir.TableDef, f ir.FieldDef) bool {
	switch t.Name {
	case "GroupRoles":
		return f.Name == "template" || f.Name == "origin"
	case "WebApps":
		return f.Name == "live_version_id"
	case "WebAppVersions":
		return f.Name == "published_at"
	}
	return false
}
