package engine

import (
	"context"
	"fmt"
	"reflect"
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
		conditional: map[string]bool{},
	}
}

type accessCacheKey struct{}

func accessCacheFrom(ctx context.Context) *accessDecisionCache {
	if c, ok := ctx.Value(accessCacheKey{}).(*accessDecisionCache); ok && c != nil {
		return c
	}
	return nil
}

func withAccessCache(ctx context.Context) context.Context {
	if accessCacheFrom(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, accessCacheKey{}, newAccessDecisionCache())
}

// accessCacheByCtx shares one decision cache across the row fields of
// a document run through graphql.Do directly (no Engine.execute to
// install one): the cache is keyed by the request context's pointer,
// so rows resolved under the same context share decisions while
// distinct requests do not. Engine.execute installs its own cache
// first, which takes precedence.
var accessCacheByCtx sync.Map // uintptr (context pointer) -> *accessDecisionCache

func accessCacheFor(ctx context.Context) context.Context {
	if accessCacheFrom(ctx) != nil {
		return ctx
	}
	// Share one decision cache and one group memo across every row
	// field of the same document: keyed by the request context's
	// pointer, so distinct requests never share. The memo is only
	// installed when no Engine.execute group memo already is.
	if v := reflect.ValueOf(ctx); v.Kind() == reflect.Pointer && !v.IsNil() {
		c, _ := accessCacheByCtx.LoadOrStore(v.Pointer(), newAccessDecisionCache())
		out := context.WithValue(ctx, accessCacheKey{}, c.(*accessDecisionCache))
		if _, ok := ctx.Value(groupMemoKey{}).(*groupMemo); !ok {
			m, _ := accessGroupsByCtx.LoadOrStore(v.Pointer(), &groupMemo{})
			out = context.WithValue(out, groupMemoKey{}, m.(*groupMemo))
		}
		return out
	}
	return withAccessCache(ctx)
}

// authorizeWriteDecisionCached is authorizeWriteDecision through the
// request's accessDecisionCache when one is installed; without one it
// is authorizeWriteDecision itself.
func authorizeWriteDecisionCached(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any) (bool, error) {
	c := accessCacheFrom(ctx)
	if c == nil {
		return authorizeWriteDecision(ctx, eng, scope, ds, t, action, kind, id, values)
	}
	return c.authorizeWrite(ctx, eng, scope, ds, t, action, kind, id, values)
}

func (c *accessDecisionCache) authorizeWrite(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any) (bool, error) {
	// Plain (row-less) decisions depend only on (table, action, target
	// path). With no WriteScope the target path is always "", so the
	// question is the same for every row and can be decided once. With
	// a scope, the target path depends on the row's group, so the
	// decision is left to authorizeWriteDecision (the permissions
	// engine still caches the resolved rule sets per target path).
	if scope == nil && len(values) == 0 && !c.isConditional(ctx, eng, t, action) {
		key := t.Name + "\x00" + action + "\x00" + kind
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
	// A decision with a patch (or a conditional delete) depends on the
	// stored row and the patch when rules are conditional; with no
	// conditional rule resolved it is the plain decision for (table,
	// action, target path). Either way the answer is decided once per
	// distinct (stored row, patch) and the permissions engine caches
	// the resolved rule sets, so rows of one group cost no more
	// permission queries than one row. The plain reuse above only
	// fires without a WriteScope, where the target path is always "".
	if scope == nil && ds != nil && id != nil && c.isConditional(ctx, eng, t, action) {
		stored, err := ds.GetByID(ctx, t, AllColumns(t), id)
		if err != nil || stored == nil {
			return authorizeWriteDecision(ctx, eng, scope, ds, t, action, kind, id, values)
		}
		// kind is part of the key: a delete (values nil) and an update
		// of the same row are different questions.
		key := kind + "\x00" + accessDecisionKey(t, action, stored, values)
		c.mu.Lock()
		if ok, seen := c.rows[key]; seen {
			err := c.rowsErr[key]
			c.mu.Unlock()
			return ok, err
		}
		c.mu.Unlock()
		ok, err := authorizeWriteDecision(ctx, eng, scope, ds, t, action, kind, id, values)
		c.mu.Lock()
		c.rows[key], c.rowsErr[key] = ok, err
		c.mu.Unlock()
		return ok, err
	}
	return authorizeWriteDecision(ctx, eng, scope, ds, t, action, kind, id, values)
}

// isConditional reports, once per (table, action) per request,
// whether the resolved rules for the action carry a condition. The
// permissions engine caches the resolved rule sets, so this is one
// engine lookup per triple, not one per row.
func (c *accessDecisionCache) isConditional(ctx context.Context, eng *permissions.Engine, t ir.TableDef, action string) bool {
	key := t.Name + "\x00" + action
	c.mu.Lock()
	if v, seen := c.conditional[key]; seen {
		c.mu.Unlock()
		return v
	}
	c.mu.Unlock()
	u, _ := auth.UserFromContext(ctx)
	need, err := eng.HasConditionalRules(ctx, permissions.Request{UserID: u.ID, ResourceType: strings.ToLower(t.Name), Action: action, ActorKind: u.Kind})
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
	ok, err := authorizeWriteDecisionCached(r.ctx, r.b.perms, r.b.rowAccessDeps.scope(), r.b.ds, r.t, permissions.ActionDelete, "delete", r.id, nil)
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
	if !decideTicketUpdate(r.ctx, r.b.perms, r.b.rowAccessDeps.scope(), r.b.ds, r.t, r.id, patch) {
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
	if hookRefusesColumn(r.ctx, r.t, f, r.row) {
		return false, nil
	}
	patch := map[string]any{f.Name: probeValue(f, r.row[f.Name])}
	if isTicketUpdateTable(r.t) {
		return decideTicketUpdate(r.ctx, r.b.perms, r.b.rowAccessDeps.scope(), r.b.ds, r.t, r.id, patch), nil
	}
	ok, err := authorizeWriteDecisionCached(r.ctx, r.b.perms, r.b.rowAccessDeps.scope(), r.b.ds, r.t, permissions.ActionWrite, "update", r.id, patch)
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
// same request context share one lookup, even when the document ran
// through graphql.Do directly (no Engine.execute to install a
// groupMemo). The memo is keyed by the context pointer, like the
// access decision cache, and is discarded with the request.
var accessGroupsByCtx sync.Map // uintptr (context pointer) -> *groupMemo

func accessGroupsMemoed(resolve GroupResolver) GroupResolver {
	return func(ctx context.Context) (GroupSet, error) {
		if _, ok := ctx.Value(groupMemoKey{}).(*groupMemo); ok {
			return resolve(ctx) // memoGroups already wraps this
		}
		if v := reflect.ValueOf(ctx); v.Kind() == reflect.Pointer && !v.IsNil() {
			m, _ := accessGroupsByCtx.LoadOrStore(v.Pointer(), &groupMemo{})
			memo := m.(*groupMemo)
			memo.mu.Lock()
			defer memo.mu.Unlock()
			if memo.done {
				return memo.set, nil
			}
			set, err := resolve(ctx)
			if err != nil {
				return GroupSet{}, err
			}
			memo.set, memo.done = set, true
			return set, nil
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
