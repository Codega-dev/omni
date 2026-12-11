package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine/validate"
	"example.com/omni/internal/schemaops"
	"example.com/omni/ltree"
)

// ValidationError carries one or more validate-rule failures. The
// GraphQL layer surfaces it as a structured error so the client can
// route failures back to specific fields. It wraps the per-field
// errors from the validate package but adds a single Error() string
// for the GraphQL transport.
type ValidationError struct {
	Failures []validate.Error
}

func (e *ValidationError) Error() string {
	parts := make([]string, len(e.Failures))
	for i, f := range e.Failures {
		parts[i] = fmt.Sprintf("%s: %s", f.Field, f.Message)
	}
	return "validation failed: " + strings.Join(parts, "; ")
}

// RegisterBuiltinHooks installs the engine's built-in hooks against
// h, one per table whose shape calls for it. These hooks fire ahead
// of any caller-supplied hook and ahead of the permission check, so
// the data they shape (e.g., a computed ltree path) reaches both
// user hooks and the DataSource.
//
// Today the only built-in is the ltree auto-compute hook (M3); the
// validation built-in (M2) and the default-deny scoping built-in (M9)
// will register here too.
//
// BuiltinOption tunes RegisterBuiltinHooks. WithGroupResolver wires the
// scoped parent / link-endpoint readability checks; without it those
// checks are skipped (tests without scoping). WithRoleHolders wires the
// ticket-move role check; without it no named role is ever held.
type BuiltinOption func(*builtinOptions)

type builtinOptions struct {
	groups      GroupResolver
	roleHolders RoleHolderFunc
}

// WithGroupResolver returns a BuiltinOption carrying the caller's group
// memberships resolver for scoped parent and link checks.
func WithGroupResolver(g GroupResolver) BuiltinOption {
	return func(o *builtinOptions) { o.groups = g }
}

// RoleHolderFunc reports which of names the user holds with reach to the
// ticket's group: a membership in the target group (groupPath), in an
// ancestor of it, or in the root system group, joined to GroupRoles on
// name. The production implementation is one SQL query beside
// resolvePermissionsSQL (cmd/omni/main.go); tests pass a stub or leave
// it nil, in which case no named role is held.
type RoleHolderFunc func(ctx context.Context, userID string, names []string, groupPath string) (held []string, err error)

// WithRoleHolders returns a BuiltinOption carrying the role-holder
// function the ticket-move hook uses to check named transition roles.
func WithRoleHolders(fn RoleHolderFunc) BuiltinOption {
	return func(o *builtinOptions) { o.roleHolders = fn }
}

// The ds argument is captured by hooks that need to look up sibling
// rows (the ltree hook reads parent rows to compute child paths).
func RegisterBuiltinHooks(s ir.Schema, ds DataSource, h *Hooks, opts ...BuiltinOption) {
	if h == nil {
		return
	}
	var bo builtinOptions
	for _, o := range opts {
		o(&bo)
	}
	ticketKindValues := map[string]bool{}
	flatKinds := map[string]string{}
	flatDefs := map[string]ir.TableDef{}
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if hasLtreePath(t) && hasSelfReferencingParent(t) {
			registerLtreeAutoCompute(t, ds, h, bo.groups)
		}
		// Flattened ticket-kind defs get the ticket variant: same id+path
		// computation, but the parent row lives in the anchor table (a
		// ticket may nest under any kind).
		if isTicketFlat(t) {
			if anchor, ok := s.Tables[ir.TicketAnchorTable]; ok {
				registerTicketLtreeAutoCompute(t, anchor, ds, h, bo.groups)
				ticketKindValues[strings.ToLower(t.Name)] = true
				flatKinds[t.Name] = strings.ToLower(t.Name)
				flatDefs[t.Name] = t
			}
		}
		if isTicketLinkTable(t) {
			if anchor, ok := s.Tables[ir.TicketAnchorTable]; ok {
				registerTicketLinkGuard(t, anchor, ds, h, bo.groups)
			}
		}
		if tableHasValidators(t) {
			registerValidation(t, h)
		}
		if hasOwnerColumn(t) {
			registerOwnerAutoFill(t, h)
		}
	}
	// Direct anchor writes also validate link-shaped rows when the
	// Tickets table itself carries the link shape (never in practice —
	// the guard above covers the TicketLinks table).
	if anchor, ok := s.Tables[ir.TicketAnchorTable]; ok {
		_ = anchor
	}
	if len(ticketKindValues) > 0 {
		registerTicketAnchorGuard(ticketKindValues, h)
	}
	registerWorkflowRowGuards(s, ds, h)
	registerIdempotencyGuard(h)
	registerCommentHooks(s, ds, h)
	if g, ok := s.Tables["Groups"]; ok {
		if _, has := g.FieldsByName["handle"]; has {
			registerGroupHandleGuard(s, ds, h)
		}
	}
	// Kind fan-out for direct anchor writes (state–function binding Q6):
	// typed mutations publish their own kind events, so only the generic
	// anchor path needs this.
	if anchor, ok := s.Tables[ir.TicketAnchorTable]; ok && len(flatDefs) > 0 {
		registerTicketKindFanout(flatDefs, anchor, ds, h)
	}
	// State defaulting covers bare-anchor creates and every typed kind
	// (the anchor guard keeps typed discriminators off the anchor path,
	// so the two registrations never overlap on one row).
	if _, anchorOK := s.Tables[ir.TicketAnchorTable]; anchorOK {
		registerTicketStateDefault(s, ds, h, flatKinds)
		// Move validation rides the same tables: the anchor and every
		// flattened ticket kind.
		registerTicketMoves(s, ds, h, flatKinds, bo.roleHolders)
	}
	// A @scoped create with no group_id and no group resolver must be
	// refused with the engine's own message, never a raw NOT NULL
	// violation. This runs in both configurations (builtin registers in
	// both), but must not pre-empt the scoped hook's fill, which runs
	// after builtin hooks, nor a builtin stamp that fills the group
	// from another row (e.g. comments stamp from their ticket). Hence
	// it registers last within builtin (after comment hooks) and skips
	// when scoped enforcement will handle the table (see
	// RegisterScopedHooks, which marks the bypass).
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if t.Directives.Scoped {
			registerScopedGroupRequired(t, h)
		}
	}
}

// scopedGuardBypass marks tables where scoped enforcement will handle a
// missing group_id. RegisterBuiltinHooks registers the resolver-less
// guard for every @scoped table; RegisterScopedHooks sets the bypass so
// the guard skips and the scoped fill (single-membership auto-fill or
// the 'belongs to N groups' error) owns the path. Without this, a
// builtin-registered guard would run before the scoped fill and refuse a
// create the fill would have completed — including test harnesses that
// wire builtin without a resolver and scoped with one.
var scopedGuardBypass = map[*Hooks]map[string]bool{}

// hasOwnerColumn reports whether t carries the conventional
// `owner_user_id` foreign-key column. Like `path` and `parent_id`, the
// name is fixed by convention: an arbitrary user FK (e.g. assignee_id)
// stays out of scope and is filled in by the caller, not the engine.
func hasOwnerColumn(t ir.TableDef) bool {
	f, ok := t.FieldsByName["owner_user_id"]
	return ok && f.References != nil
}

// registerOwnerAutoFill stamps owner_user_id with the authenticated
// caller's user ID on create when the input doesn't already carry one.
// File-upload inputs have no owner field, so for file blocks this hook
// is the only path by which a row gets its accountability owner. An
// explicit owner_user_id in the input is left untouched (an admin tool
// may assign ownership). A caller with no user identity —
// an unauthenticated request — hitting a
// non-nullable owner column is rejected with a clear message rather than
// surfacing as a raw NOT NULL violation from Postgres.
func registerOwnerAutoFill(t ir.TableDef, h *Hooks) {
	tableName := t.Name
	required := !t.FieldsByName["owner_user_id"].Nullable
	h.BeforeCreate(tableName, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		if v, ok := input["owner_user_id"].(string); ok && v != "" {
			return nil // caller assigned ownership explicitly — respect it
		}
		u, _ := auth.UserFromContext(ctx)
		if u.ID != "" {
			input["owner_user_id"] = u.ID
			return nil
		}
		if required {
			return fmt.Errorf("%s: owner_user_id requires an authenticated user with a user identity, so create with a per-user API key", tableName)
		}
		return nil
	})
}

// registerScopedGroupRequired refuses a @scoped create with no group_id
// when no group resolver handles it. Without it the row would reach the
// insert with a null group_id and surface as a raw NOT NULL violation
// from the database. When scoped enforcement will handle the table the
// guard skips: the scoped hook's fill (single-membership auto-fill) or
// its 'group_id is required (caller belongs to N groups)' error owns
// the path, and the guard — registered last within builtin, still
// before scoped hooks — must not pre-empt that fill.
func registerScopedGroupRequired(t ir.TableDef, h *Hooks) {
	tableName := t.Name
	h.BeforeCreate(tableName, func(_ context.Context, _ ir.TableDef, input map[string]any) error {
		if byTable, ok := scopedGuardBypass[h]; ok && byTable[tableName] {
			return nil
		}
		if v, ok := input["group_id"].(string); ok && v != "" {
			return nil
		}
		if v := input["group_id"]; v != nil && fmt.Sprint(v) != "" && fmt.Sprint(v) != "<nil>" {
			return nil
		}
		return fmt.Errorf("%s: group_id is required", tableName)
	})
}

// tableHasValidators reports whether any field on t carries a
// validate(...) rule. Registering a no-op hook on tables that don't
// need it would waste a closure per table on every request.
func tableHasValidators(t ir.TableDef) bool {
	for i := range t.Fields {
		if len(t.Fields[i].Validators) > 0 {
			return true
		}
	}
	return false
}

// registerValidation wires the validate-runtime built-ins for one
// table: every validator on every field runs before any user hook.
// The hook collects all failures across all fields rather than
// stopping at the first — clients want to display every error at once.
func registerValidation(t ir.TableDef, h *Hooks) {
	tableName := t.Name
	run := func(input map[string]any) error {
		var failures []validate.Error
		for i := range t.Fields {
			f := &t.Fields[i]
			for _, r := range f.Validators {
				if err := validate.ApplyRule(f.Name, r.Kind, r.Args, input); err != nil {
					var ve *validate.Error
					if asVE, ok := err.(*validate.Error); ok {
						ve = asVE
					} else {
						// Registry miss or other coding error: surface it
						// directly so a debugger sees the underlying cause.
						return fmt.Errorf("%s: %w", tableName, err)
					}
					failures = append(failures, *ve)
				}
			}
		}
		if len(failures) > 0 {
			return &ValidationError{Failures: failures}
		}
		return nil
	}
	h.BeforeCreate(tableName, func(_ context.Context, _ ir.TableDef, input map[string]any) error {
		return run(input)
	})
	h.BeforeUpdate(tableName, func(_ context.Context, _ ir.TableDef, _ any, input map[string]any) error {
		return run(input)
	})
}

// hasLtreePath reports whether t carries a `path ltree` column. The
// column name is fixed by convention — auto-compute only triggers on
// the canonical spelling so an arbitrary `breadcrumbs ltree` column
// stays out of scope.
func hasLtreePath(t ir.TableDef) bool {
	f, ok := t.FieldsByName["path"]
	return ok && f.Type.Base == "ltree"
}

// hasSelfReferencingParent reports whether t has a `parent_id` column
// referencing t itself. Both directions of the test matter: a
// parent_id pointing at another table is a different relationship and
// must not trigger ltree auto-compute.
func hasSelfReferencingParent(t ir.TableDef) bool {
	f, ok := t.FieldsByName["parent_id"]
	if !ok || f.References == nil {
		return false
	}
	return f.References.Table == t.Name
}

// isAutoManagedLtreePath reports whether f is the auto-managed materialized
// `path` column of t — the ltree registerLtreeAutoCompute fills in from
// parent_id + the new row id. Such a column is computed server-side, so it must
// not surface as a client-supplied create/update input: a required
// `path: Ltree!` input would force every caller to send a value the hook then
// overrides (and a wrong/empty value to slip through on any path the hook
// misses). The predicate mirrors the hook-registration conditions in
// RegisterBuiltinHooks — self-referencing trees and flattened ticket-kind
// defs (whose tree lives on the anchor) — so the input shape and the
// auto-compute never drift.
func isAutoManagedLtreePath(t ir.TableDef, f ir.FieldDef) bool {
	return f.Name == "path" && f.Type.Base == "ltree" &&
		(hasSelfReferencingParent(t) || isTicketFlat(t))
}

// hasNameColumn reports whether t carries the conventional `name` text column —
// the human label that, within a self-referencing tree, is unique per parent.
func hasNameColumn(t ir.TableDef) bool {
	f, ok := t.FieldsByName["name"]
	return ok && f.Type.Base == "text"
}

// isNamedHierarchy reports whether t is a named tree: a self-referencing
// parent_id plus a `name` column. Such a table treats (parent, name) — and
// group_id, when @scoped — as a natural key, so its create is get-or-create
// rather than allowing two siblings with the same name. A tree keyed by some
// other label (e.g. Tickets, which nests by `title`) is unaffected, because the
// label column isn't named `name`.
func isNamedHierarchy(t ir.TableDef) bool {
	return hasSelfReferencingParent(t) && hasNameColumn(t)
}

// registerLtreeAutoCompute wires the create-side hook for one
// hierarchical table plus the reparent planner on update: one UPDATE
// rewrites the whole subtree's paths (see SubtreeMover), with a cycle
// check. Creating or moving under a parent the caller cannot read is
// rejected as not-found so existence does not leak across groups.
func registerLtreeAutoCompute(t ir.TableDef, ds DataSource, h *Hooks, groups GroupResolver) {
	tableName := t.Name
	h.BeforeCreate(tableName, func(ctx context.Context, t ir.TableDef, input map[string]any) error {
		// Generate the new row's ID up front so Child() can build the
		// path from it. Overrides the Postgres `default(gen_random_uuid())`,
		// which would otherwise mean a chicken-and-egg between path
		// and id.
		newID, ok := input["id"].(string)
		if !ok || newID == "" {
			newID = uuid.NewString()
			input["id"] = newID
		}
		parentID, _ := input["parent_id"].(string)
		var parentPath string
		if parentID != "" {
			pp, err := resolveParent(ctx, ds, t, parentID, groups)
			if err != nil {
				return fmt.Errorf("ltree auto-compute: %w", err)
			}
			parentPath = pp
		}
		path, err := ltree.Child(parentPath, newID)
		if err != nil {
			return fmt.Errorf("ltree auto-compute: %w", err)
		}
		// Fail loudly rather than let an empty path reach a NOT NULL column —
		// a non-null materialized-path column must always end up populated.
		if path == "" {
			return fmt.Errorf("ltree auto-compute: computed empty path for %s (parent=%q, id=%s)", tableName, parentID, newID)
		}
		input["path"] = path
		return nil
	})
	h.BeforeUpdate(tableName, func(ctx context.Context, t ir.TableDef, id any, input map[string]any) error {
		return planReparent(ctx, ds, t, t, id, input, groups)
	})
}

// schemaFragmentsDef stands in for the server-managed schema_fragments
// table, which is not part of the DSL schema: the handle guard reads it
// through the DataSource like any other table.
var schemaFragmentsDef = ir.TableDef{Name: "schema_fragments"}

// registerGroupHandleGuard guards Groups.handle, the group's namespace. A
// handle must have the handle shape, must not be a name something else
// already holds (a core table, a plugin, another group's handle, a
// fragment: schemaops.ReservedNames is the one list), and once set cannot
// change (or be cleared) while a fragment owned by the group exists,
// because that fragment is named for it and its tables carry it as a
// prefix. Setting a handle for the first time is always allowed: a group
// whose fragment predates handles (still named group:<uuid>) recovers by
// setting one, and the schema gate then serves that fragment under it.
func registerGroupHandleGuard(s ir.Schema, ds DataSource, h *Hooks) {
	groups := s.Tables["Groups"]
	check := func(ctx context.Context, current string, id any, input map[string]any) error {
		raw, present := input["handle"]
		if !present {
			return nil
		}
		handle, _ := raw.(string)
		if handle == current {
			return nil
		}
		if id != nil && current != "" {
			rows, err := ds.List(ctx, schemaFragmentsDef, []string{"name"}, ListOptions{
				Filter: map[string]any{"owner_kind": schemaops.OwnerGroup, "owner_id": fmt.Sprint(id)},
			})
			if err != nil {
				return fmt.Errorf("group handle: read fragments: %w", err)
			}
			if len(rows) > 0 {
				return fmt.Errorf("group handle: cannot change %q: fragment %q is named for it and its tables carry it as a prefix", current, fmt.Sprint(rows[0]["name"]))
			}
		}
		if handle == "" {
			return nil
		}
		if err := schemaops.CheckHandleShape(handle); err != nil {
			return fmt.Errorf("group %w", err)
		}
		rows, err := ds.List(ctx, schemaFragmentsDef, []string{"name", "dsl", "owner_kind", "owner_id"}, ListOptions{})
		if err != nil {
			return fmt.Errorf("group handle: read fragments: %w", err)
		}
		frags := make([]schemaops.Fragment, 0, len(rows))
		for _, r := range rows {
			f := schemaops.Fragment{}
			f.Name, _ = r["name"].(string)
			f.DSL, _ = r["dsl"].(string)
			f.OwnerKind, _ = r["owner_kind"].(string)
			f.OwnerID, _ = r["owner_id"].(string)
			frags = append(frags, f)
		}
		var plugins []string
		if pt, ok := s.Tables["Plugins"]; ok {
			prows, err := ds.List(ctx, pt, []string{"name"}, ListOptions{})
			if err != nil {
				return fmt.Errorf("group handle: read plugins: %w", err)
			}
			for _, r := range prows {
				if n, _ := r["name"].(string); n != "" {
					plugins = append(plugins, n)
				}
			}
		}
		// Another group holding the handle (the unique index refuses it
		// too; read here so the refusal names the reserver).
		var handles []string
		grows, err := ds.List(ctx, groups, []string{"handle"}, ListOptions{Filter: map[string]any{"handle": handle}})
		if err != nil {
			return fmt.Errorf("group handle: read groups: %w", err)
		}
		for _, r := range grows {
			if hv, _ := r["handle"].(string); hv != "" {
				handles = append(handles, hv)
			}
		}
		reserved := schemaops.ReservedNames(frags, schemaops.CoreTableNames(frags), plugins, handles)
		// Tables the running schema declares but no core fragment records
		// (a database whose fragments predate them) are core too.
		for _, n := range s.TableNames() {
			if _, ok := reserved[strings.ToLower(n)]; !ok && strings.EqualFold(n, handle) {
				reserved[strings.ToLower(n)] = "table " + n
			}
		}
		if err := schemaops.CheckNameNotReserved(handle, "", reserved); err != nil {
			return fmt.Errorf("group handle: %w", err)
		}
		return nil
	}
	h.BeforeCreate("Groups", func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		return check(ctx, "", nil, input)
	})
	h.BeforeUpdate("Groups", func(ctx context.Context, _ ir.TableDef, id any, input map[string]any) error {
		if _, present := input["handle"]; !present {
			return nil
		}
		cur, err := ds.GetByID(ctx, groups, []string{"handle"}, id)
		if err != nil {
			return fmt.Errorf("group handle: read group: %w", err)
		}
		current := ""
		if cur != nil {
			current, _ = cur["handle"].(string)
		}
		return check(ctx, current, id, input)
	})
}
