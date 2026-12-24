package engine

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"example.com/omni/gen/ir"
)

// RegisterScopedHooks installs default-deny enforcement on every
// @scoped table in s. The semantics:
//
//   - BeforeList: the user's Visible group set is injected as
//     ListOptions.GroupScope, restricting the SQL to rows whose
//     group_id is in the user's set. No membership means no rows.
//   - BeforeRead: rejects if the row's group_id (looked up via ds is
//     omitted here — instead the after_read hook gates by reading
//     row["group_id"]).
//   - AfterRead: drops a row whose group_id is not in the user's
//     Visible set. This catches single-row paths (getByID, FK lookups)
//     without a pre-query.
//   - BeforeCreate / BeforeUpdate: rejects if the inbound group_id
//     is not in the user's Visible set; if no group_id is supplied and
//     the user holds exactly one Direct membership, that group is
//     filled in.
//   - BeforeDelete: a no-op at this seam. The resolver's
//     scopeHidden gate runs the permission hooks as for a missing
//     id before answering as one, so a hidden row is
//     indistinguishable from a nonexistent id.
//
// Hooks registered here fire before the permission-engine hooks but
// after the validation built-ins, matching the order in engine.New.
// Caller-registered hooks (in cfg.Hooks) fire LAST, so they see the
// post-scope state.
func RegisterScopedHooks(s ir.Schema, h *Hooks, resolver GroupResolver) {
	if h == nil || resolver == nil {
		return
	}
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		if !t.Directives.Scoped {
			continue
		}
		// The builtin resolver-less guard skips tables scoped
		// enforcement handles, so its BeforeCreate (registered before
		// this fill) never pre-empts the single-membership auto-fill.
		if _, ok := scopedGuardBypass[h]; !ok {
			scopedGuardBypass[h] = map[string]bool{}
		}
		scopedGuardBypass[h][t.Name] = true
		registerScopeEnforcement(t, h, resolver)
	}
}

func registerScopeEnforcement(t ir.TableDef, h *Hooks, resolver GroupResolver) {
	tableName := t.Name

	h.BeforeList(tableName, func(ctx context.Context, _ ir.TableDef, opt *ListOptions) error {
		set, err := resolver(ctx)
		if err != nil {
			return fmt.Errorf("scoping %s: resolve groups: %w", tableName, err)
		}
		// non-nil-but-possibly-empty slice — SQL and stub both treat
		// nil as "unscoped" and empty as "no access".
		visible := set.Visible
		if visible == nil {
			visible = []string{}
		}
		opt.GroupScope = visible
		return nil
	})

	// AfterRead gates single-row paths (getByID, FK joins). It also
	// fires after list — but the list path already restricted the SQL
	// to scoped rows, so this is a no-op overhead for the common case.
	h.AfterRead(tableName, func(ctx context.Context, _ ir.TableDef, row map[string]any) error {
		gid := groupIDString(row["group_id"])
		set, err := resolver(ctx)
		if err != nil {
			return fmt.Errorf("scoping %s: resolve groups: %w", tableName, err)
		}
		if !contains(set.Visible, gid) {
			return fmt.Errorf("scoping %s: row's group_id is outside the caller's memberships", tableName)
		}
		return nil
	})

	h.BeforeCreate(tableName, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		set, err := resolver(ctx)
		if err != nil {
			return fmt.Errorf("scoping %s: resolve groups: %w", tableName, err)
		}
		gid, _ := input["group_id"].(string)
		if gid == "" {
			// Convenience: if the user directly holds exactly one
			// membership, fill it in. Keyed on Direct, not Visible,
			// so a parent-group admin stays a single-group caller.
			// Multi-group users must specify; no-group users are
			// blocked.
			if len(set.Direct) == 1 {
				input["group_id"] = set.Direct[0]
				return nil
			}
			return fmt.Errorf("scoping %s: group_id is required (caller belongs to %d groups)", tableName, len(set.Direct))
		}
		if !contains(set.Visible, gid) {
			return fmt.Errorf("scoping %s: group_id %q is outside the caller's memberships", tableName, gid)
		}
		return nil
	})

	h.BeforeUpdate(tableName, func(ctx context.Context, _ ir.TableDef, _ any, input map[string]any) error {
		gid, present := input["group_id"]
		if !present {
			// Update isn't moving the row; the stored row's visibility
			// is gated by the resolver's scopeHidden pre-check, which
			// runs the permission hooks as for a missing id before
			// answering as one.
			return nil
		}
		set, err := resolver(ctx)
		if err != nil {
			return fmt.Errorf("scoping %s: resolve groups: %w", tableName, err)
		}
		gidStr, _ := gid.(string)
		if !contains(set.Visible, gidStr) {
			return fmt.Errorf("scoping %s: group_id %q is outside the caller's memberships", tableName, gidStr)
		}
		return nil
	})

	h.BeforeDelete(tableName, func(ctx context.Context, t ir.TableDef, id any) error {
		// The stored row's visibility is gated by the resolver's
		// scopeHidden pre-check, which runs the permission hooks as
		// for a missing id before answering as one — a row outside
		// the caller's groups is indistinguishable from one that
		// doesn't exist.
		return nil
	})
}

// groupIDString normalises a row's group_id to a canonical UUID string so it
// can be compared against the resolver's group ids (which come from
// `SELECT group_id::text`, i.e. canonical strings). PgxSource already
// normalizes uuid columns to canonical strings; the [16]byte branch is
// for values that did not come through PgxSource (NOTIFY payloads,
// direct rows.Values, test inputs), where a plain string assertion
// would otherwise fail — leaving gid empty and rejecting every scoped
// read. Mirrors the [16]byte handling in UUIDScalar.Serialize.
func groupIDString(v any) string {
	switch g := v.(type) {
	case string:
		return g
	case [16]byte:
		return uuid.UUID(g).String()
	case uuid.UUID:
		return g.String()
	case []byte:
		if id, err := uuid.FromBytes(g); err == nil {
			return id.String()
		}
	}
	return ""
}

// contains reports whether s appears in list.
func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
