package engine

import (
	"context"
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/permissions"
)

// rootGroupPath is the ltree path of the root group, matching
// cmd/omni/writescope.go. A grant held in this group makes its holder
// a root reader of a table.
const rootGroupPath = "system"

// identityTables are the ten tables whose rows are filtered by the
// identity-visibility rules. AuditEvents, Plans and Plugins are
// intentionally not covered.
var identityTables = []string{
	"Groups", "GroupRoles", "RolePermissions", "Memberships",
	"SignupRules", "Users", "ApiKeys", "OAuthIdentities",
	"OAuthGrants", "OAuthClients",
}

// groupInfo is the slice of a Groups row the visibility rules need.
type groupInfo struct {
	path  string
	kind  string
	owner string
	orgID string
}

// RegisterIdentityVisibility installs the row-visibility filter on the
// identity tables. It follows the same three points as comment
// visibility: BeforeList narrows lists/aggregates/grouped counts,
// AfterRead drops a hidden row as "not found", and the subscription
// gate (identityEventVisible) drops events for rows a subscriber may
// not see. A root reader of a table (a caller the permission engine
// allows read on it with the root group's path as the target) sees
// every row. A caller with no identity sees nothing. There is no
// bypass by caller kind.
func RegisterIdentityVisibility(s ir.Schema, h *Hooks, args ...any) {
	var ds DataSource
	var resolver GroupResolver
	var perms *permissions.Engine
	for _, a := range args {
		switch v := a.(type) {
		case DataSource:
			ds = v
		case GroupResolver:
			resolver = v
		case func(context.Context) (GroupSet, error):
			resolver = GroupResolver(v)
		case *permissions.Engine:
			perms = v
		}
	}
	if h == nil {
		return
	}
	for _, name := range identityTables {
		t, ok := s.Tables[name]
		if !ok {
			continue
		}
		registerIdentityVisibility(s, t, h, ds, resolver, perms)
	}
}

// Aliases for callers that name the registration differently.
func RegisterIdentityTableVisibility(s ir.Schema, h *Hooks, args ...any) {
	RegisterIdentityVisibility(s, h, args...)
}
func RegisterIdentityHooks(s ir.Schema, h *Hooks, args ...any) {
	RegisterIdentityVisibility(s, h, args...)
}
func RegisterIdentityTableHooks(s ir.Schema, h *Hooks, args ...any) {
	RegisterIdentityVisibility(s, h, args...)
}

func registerIdentityVisibility(s ir.Schema, t ir.TableDef, h *Hooks, ds DataSource, resolver GroupResolver, perms *permissions.Engine) {
	tableName := t.Name
	h.BeforeList(tableName, func(ctx context.Context, _ ir.TableDef, opt *ListOptions) error {
		if identityRootReader(ctx, perms, tableName) {
			u, _ := auth.UserFromContext(ctx)
			if u.ID != "" {
				return nil
			}
		}
		u, ok := auth.UserFromContext(ctx)
		if !ok || u.ID == "" {
			andGate(opt, Predicate{Op: OpIsNull, Column: "id", Value: true})
			return nil
		}
		set, _ := identityGroups(ctx, resolver)
		reach := savedFilterReach(set)
		reachSet := map[string]bool{}
		for _, g := range reach {
			reachSet[g] = true
		}
		groups := identityLoadGroups(ctx, ds, s)
		visibleGroupIDs := identityVisibleGroupIDs(groups, reachSet, set, u.ID)
		vgSlice := make([]any, 0, len(visibleGroupIDs))
		for id := range visibleGroupIDs {
			vgSlice = append(vgSlice, id)
		}
		reachSlice := make([]any, 0, len(reach))
		for _, g := range reach {
			reachSlice = append(reachSlice, g)
		}
		orgPaths := identityOrgPaths(set, groups)

		switch tableName {
		case "Groups":
			ids := make([]any, 0, len(groups))
			for id, g := range groups {
				if identityGroupVisible(id, g, reachSet, orgPaths, u.ID) {
					ids = append(ids, id)
				}
			}
			if len(ids) == 0 {
				andGate(opt, Predicate{Op: OpIsNull, Column: "id", Value: true})
				return nil
			}
			andGate(opt, Predicate{Op: OpIn, Column: "id", Value: ids})
		case "GroupRoles":
			if len(vgSlice) == 0 {
				andGate(opt, Predicate{Op: OpIsNull, Column: "id", Value: true})
				return nil
			}
			andGate(opt, Predicate{Op: OpIn, Column: "group_id", Value: vgSlice})
		case "RolePermissions":
			// visible roles: GroupRoles whose group is visible
			roleIDs := identityVisibleRoleIDs(ctx, ds, s, visibleGroupIDs)
			if len(roleIDs) == 0 {
				andGate(opt, Predicate{Op: OpIsNull, Column: "id", Value: true})
				return nil
			}
			rSlice := make([]any, 0, len(roleIDs))
			for id := range roleIDs {
				rSlice = append(rSlice, id)
			}
			andGate(opt, Predicate{Op: OpIn, Column: "group_role_id", Value: rSlice})
		case "Memberships":
			preds := []Predicate{}
			if len(reachSlice) > 0 {
				preds = append(preds, Predicate{Op: OpIn, Column: "group_id", Value: reachSlice})
			}
			preds = append(preds, Predicate{Op: OpEq, Column: "user_id", Value: u.ID})
			andGate(opt, Predicate{Op: OpOr, Sub: preds})
		case "SignupRules":
			if len(reachSlice) == 0 {
				andGate(opt, Predicate{Op: OpIsNull, Column: "id", Value: true})
				return nil
			}
			andGate(opt, Predicate{Op: OpIn, Column: "group_id", Value: reachSlice})
		case "Users":
			ids := identityVisibleUserIDs(ctx, ds, s, reachSet, u.ID)
			if len(ids) == 0 {
				andGate(opt, Predicate{Op: OpIsNull, Column: "id", Value: true})
				return nil
			}
			uSlice := make([]any, 0, len(ids))
			for id := range ids {
				uSlice = append(uSlice, id)
			}
			andGate(opt, Predicate{Op: OpIn, Column: "id", Value: uSlice})
		case "ApiKeys", "OAuthIdentities", "OAuthGrants":
			andGate(opt, Predicate{Op: OpEq, Column: "user_id", Value: u.ID})
		case "OAuthClients":
			andGate(opt, Predicate{Op: OpIsNull, Column: "id", Value: true})
		}
		return nil
	})

	h.AfterRead(tableName, func(ctx context.Context, _ ir.TableDef, row map[string]any) error {
		if identityRootReader(ctx, perms, tableName) {
			u, _ := auth.UserFromContext(ctx)
			if u.ID != "" {
				return nil
			}
		}
		u, ok := auth.UserFromContext(ctx)
		if !ok || u.ID == "" {
			return errRowHidden
		}
		ok2, err := identityRowVisible(ctx, resolver, perms, ds, s, tableName, row, u.ID)
		if err != nil {
			return err
		}
		if !ok2 {
			return errRowHidden
		}
		return nil
	})
}

func identityRootReader(ctx context.Context, perms *permissions.Engine, table string) bool {
	u, ok := auth.UserFromContext(ctx)
	if !ok || u.ID == "" || perms == nil {
		return false
	}
	allowed, err := perms.Authorize(ctx, permissions.Request{
		UserID:       u.ID,
		ResourceType: strings.ToLower(table),
		Action:       "read",
		TargetPath:   rootGroupPath,
	})
	return err == nil && allowed
}

func identityGroups(ctx context.Context, resolver GroupResolver) (GroupSet, error) {
	if resolver == nil {
		return GroupSet{}, nil
	}
	return resolver(ctx)
}

func identityLoadGroups(ctx context.Context, ds DataSource, s ir.Schema) map[string]groupInfo {
	out := map[string]groupInfo{}
	if ds == nil {
		return out
	}
	gt, ok := s.Tables["Groups"]
	if !ok {
		return out
	}
	rows, err := ds.List(ctx, gt, AllColumns(gt), ListOptions{})
	if err != nil {
		return out
	}
	for _, r := range rows {
		id := ownerIDString(r["id"])
		if id == "" {
			continue
		}
		out[id] = groupInfo{
			path:  fmt.Sprint(r["path"]),
			kind:  fmt.Sprint(r["kind"]),
			owner: ownerIDString(r["owner_user_id"]),
			orgID: ownerIDString(r["org_id"]),
		}
	}
	return out
}

func identityOrgPaths(set GroupSet, groups map[string]groupInfo) map[string]bool {
	out := map[string]bool{}
	for _, id := range set.Direct {
		g, ok := groups[id]
		if !ok {
			continue
		}
		p := g.path
		if p == "" || p == "<nil>" {
			continue
		}
		// A personal group is never an org, whatever its path shape: a
		// personal group directly under the root looks exactly like an
		// org (system.<one label>), so resolve the org through its
		// org_id instead. Personal groups never appear in Direct, but
		// keep the rule here so the path shape alone never decides.
		if g.kind == "personal" {
			if g.orgID != "" {
				if org, ok := groups[g.orgID]; ok && org.path != "" && org.path != "<nil>" {
					out[org.path] = true
				}
			}
			continue
		}
		parts := strings.Split(p, ".")
		var org string
		if parts[0] == rootGroupPath {
			if len(parts) >= 2 {
				org = rootGroupPath + "." + parts[1]
			} else {
				org = rootGroupPath
			}
		} else {
			org = parts[0]
		}
		out[org] = true
	}
	return out
}

func identityGroupVisible(id string, g groupInfo, reachSet map[string]bool, orgPaths map[string]bool, caller string) bool {
	// A personal group is visible only through the reach set (a
	// membership at or above it) or to its owner: never because its
	// path happens to sit under an org path. A root-level personal
	// group (system.<one label>) would otherwise look like a group in
	// the org named by its own path. Check kind before reach so a
	// non-owner never sees it through a membership in an ancestor.
	if g.kind == "personal" {
		if g.owner != "" && g.owner == caller {
			return true
		}
		return reachSet[id]
	}
	if reachSet[id] {
		return true
	}
	if g.owner != "" && g.owner == caller {
		return true
	}
	path := g.path
	if path == "" || path == "<nil>" {
		return false
	}
	for org := range orgPaths {
		if path == org || strings.HasPrefix(path, org+".") {
			return true
		}
	}
	return false
}

func identityVisibleGroupIDs(groups map[string]groupInfo, reachSet map[string]bool, set GroupSet, caller string) map[string]bool {
	orgPaths := identityOrgPaths(set, groups)
	out := map[string]bool{}
	for id, g := range groups {
		if identityGroupVisible(id, g, reachSet, orgPaths, caller) {
			out[id] = true
		}
	}
	return out
}

func identityVisibleRoleIDs(ctx context.Context, ds DataSource, s ir.Schema, visibleGroupIDs map[string]bool) map[string]bool {
	out := map[string]bool{}
	if ds == nil {
		return out
	}
	grt, ok := s.Tables["GroupRoles"]
	if !ok {
		return out
	}
	rows, err := ds.List(ctx, grt, AllColumns(grt), ListOptions{})
	if err != nil {
		return out
	}
	for _, r := range rows {
		gid := ownerIDString(r["group_id"])
		if !visibleGroupIDs[gid] {
			continue
		}
		id := ownerIDString(r["id"])
		if id != "" {
			out[id] = true
		}
	}
	return out
}

func identityVisibleUserIDs(ctx context.Context, ds DataSource, s ir.Schema, reachSet map[string]bool, caller string) map[string]bool {
	out := map[string]bool{caller: true}
	if ds == nil {
		return out
	}
	mt, ok := s.Tables["Memberships"]
	if !ok {
		return out
	}
	rows, err := ds.List(ctx, mt, AllColumns(mt), ListOptions{})
	if err != nil {
		return out
	}
	for _, r := range rows {
		gid := ownerIDString(r["group_id"])
		if !reachSet[gid] {
			continue
		}
		uid := ownerIDString(r["user_id"])
		if uid != "" {
			out[uid] = true
		}
	}
	return out
}

func identityRowVisible(ctx context.Context, resolver GroupResolver, perms *permissions.Engine, ds DataSource, s ir.Schema, tableName string, row map[string]any, caller string) (bool, error) {
	if identityRootReader(ctx, perms, tableName) {
		if caller != "" {
			return true, nil
		}
	}
	set, _ := identityGroups(ctx, resolver)
	reach := savedFilterReach(set)
	reachSet := map[string]bool{}
	for _, g := range reach {
		reachSet[g] = true
	}
	groups := identityLoadGroups(ctx, ds, s)
	orgPaths := identityOrgPaths(set, groups)

	switch tableName {
	case "Groups":
		id := ownerIDString(row["id"])
		g := groupInfo{
			path:  fmt.Sprint(row["path"]),
			kind:  fmt.Sprint(row["kind"]),
			owner: ownerIDString(row["owner_user_id"]),
		}
		if gg, ok := groups[id]; ok {
			g = gg
		}
		return identityGroupVisible(id, g, reachSet, orgPaths, caller), nil
	case "GroupRoles":
		gid := ownerIDString(row["group_id"])
		g, ok := groups[gid]
		if !ok {
			return false, nil
		}
		return identityGroupVisible(gid, g, reachSet, orgPaths, caller), nil
	case "RolePermissions":
		roleID := ownerIDString(row["group_role_id"])
		if ds == nil {
			return false, nil
		}
		grt, ok := s.Tables["GroupRoles"]
		if !ok {
			return false, nil
		}
		role, err := ds.GetByID(ctx, grt, AllColumns(grt), roleID)
		if err != nil || role == nil {
			return false, nil
		}
		gid := ownerIDString(role["group_id"])
		g, ok := groups[gid]
		if !ok {
			return false, nil
		}
		return identityGroupVisible(gid, g, reachSet, orgPaths, caller), nil
	case "Memberships":
		gid := ownerIDString(row["group_id"])
		uid := ownerIDString(row["user_id"])
		return reachSet[gid] || uid == caller, nil
	case "SignupRules":
		gid := ownerIDString(row["group_id"])
		if gid == "" {
			return false, nil
		}
		return reachSet[gid], nil
	case "Users":
		id := ownerIDString(row["id"])
		if id == caller {
			return true, nil
		}
		uidSet := identityVisibleUserIDs(ctx, ds, s, reachSet, caller)
		return uidSet[id], nil
	case "ApiKeys", "OAuthIdentities", "OAuthGrants":
		return ownerIDString(row["user_id"]) == caller, nil
	case "OAuthClients":
		return false, nil
	}
	return false, nil
}

// identityEventVisible is the subscription half. It refetches the row
// by id and judges it with the subscriber's context; a delete event
// (row gone) is judged on the fields the event carries.
func (b *schemaBuilder) identityEventVisible(ctx context.Context, e eventbus.Event) bool {
	tableName := identityTableName(e.ResourceType)
	if tableName == "" {
		return true
	}
	t, ok := b.s.Tables[tableName]
	if !ok {
		return true
	}
	u, hasUser := auth.UserFromContext(ctx)
	if !hasUser || u.ID == "" {
		return false
	}
	if identityRootReader(ctx, b.perms, tableName) {
		return true
	}
	if e.ResourceID == "" || b.ds == nil {
		return false
	}
	row, err := b.ds.GetByID(ctx, t, AllColumns(t), e.ResourceID)
	if err != nil {
		return false
	}
	if row != nil {
		ok, _ := identityRowVisible(ctx, b.groups, b.perms, b.ds, b.s, tableName, row, u.ID)
		return ok
	}
	if !strings.HasSuffix(e.EventType, ".deleted") {
		return false
	}
	// synthetic row from event fields
	synth := map[string]any{"id": e.ResourceID}
	switch tableName {
	case "Memberships":
		synth["group_id"] = e.GroupID
		synth["user_id"] = e.OwnerID
	case "Groups":
		// cannot judge path; allow only if id in reach? fall through to false for safety
	case "Users":
		synth["id"] = e.ResourceID
	case "ApiKeys", "OAuthIdentities", "OAuthGrants":
		synth["user_id"] = e.OwnerID
	case "SignupRules":
		synth["group_id"] = e.GroupID
	}
	ok2, _ := identityRowVisible(ctx, b.groups, b.perms, b.ds, b.s, tableName, synth, u.ID)
	return ok2
}

func identityTableName(rt string) string {
	for _, name := range identityTables {
		if strings.ToLower(name) == rt {
			return name
		}
	}
	return ""
}
