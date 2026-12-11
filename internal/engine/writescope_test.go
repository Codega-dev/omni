package engine

import (
	"context"
	"errors"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// fakeScope anchors memberships writes in the group named by values or by
// a fixed existing row. Plugins authorize through the same TargetPaths as
// humans; there is no plugin bypass.
type fakeScope struct{}

func (fakeScope) TargetPaths(_ context.Context, table string, id any, values map[string]any) ([]string, error) {
	if table == "grouproles" && values["name"] == "system_admin" {
		return nil, errors.New("reserved role name")
	}
	if table != "memberships" {
		return nil, nil
	}
	var paths []string
	if id != nil {
		paths = append(paths, "system.acme") // the existing row's group
	}
	if g, ok := values["group"].(string); ok {
		paths = append(paths, g)
	}
	return paths, nil
}

// grantsOnlyIn allows a request only when its target path is inside root.
func grantsOnlyIn(root string) *permissions.Engine {
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		if q.TargetPath == "" || q.TargetPath == root || len(q.TargetPath) > len(root) && q.TargetPath[:len(root)+1] == root+"." {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
		}
		return nil, nil
	})
}

// Regression: writes were authorized with no target group, so a grant held
// in one subgroup reached every group, the root included.
func TestWriteScopeAnchorsHumanWrites(t *testing.T) {
	h := NewHooks()
	RegisterPermissionHooks(h, grantsOnlyIn("system.acme"), nil, fakeScope{}, nil, ir.Schema{})
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	m := ir.TableDef{Name: "Memberships"}

	if err := h.RunBeforeCreate(ctx, m, map[string]any{"group": "system.acme.team"}); err != nil {
		t.Errorf("create inside the granted subtree: %v", err)
	}
	if err := h.RunBeforeCreate(ctx, m, map[string]any{"group": "system"}); err == nil {
		t.Error("a subgroup grant must not create a membership in the root group")
	}
	if err := h.RunBeforeUpdate(ctx, m, "row-1", map[string]any{"group": "system.other"}); err == nil {
		t.Error("moving a row out of the granted subtree must be refused")
	}
	if err := h.RunBeforeDelete(ctx, m, "row-1"); err != nil {
		t.Errorf("delete inside the granted subtree: %v", err)
	}
	if err := h.RunBeforeCreate(ctx, ir.TableDef{Name: "GroupRoles"}, map[string]any{"name": "system_admin"}); err == nil {
		t.Error("a TargetPaths error must refuse the write")
	}
}

func TestWriteScopeAuthorizesPluginWritesLikeHumans(t *testing.T) {
	h := NewHooks()
	RegisterPermissionHooks(h, grantsOnlyIn("system.acme"), nil, fakeScope{}, nil, ir.Schema{})
	plugin := auth.WithUser(context.Background(), auth.User{ID: "p1", Kind: "plugin"})
	if err := h.RunBeforeCreate(plugin, ir.TableDef{Name: "Memberships"}, map[string]any{"group": "system.acme.team"}); err != nil {
		t.Errorf("a plugin grant reaching the anchor allows: %v", err)
	}
	if err := h.RunBeforeCreate(plugin, ir.TableDef{Name: "Memberships"}, map[string]any{"group": "system.other"}); err == nil {
		t.Error("a plugin grant outside the anchor must be refused")
	}
	// Reads go through the engine too: no Kind == "plugin" bypass remains.
	denyAll := permissions.New(func(context.Context, permissions.Query) ([]permissions.Rule, error) {
		return nil, nil
	})
	denied := NewHooks()
	RegisterPermissionHooks(denied, denyAll, nil, fakeScope{}, nil, ir.Schema{})
	if err := denied.RunBeforeRead(plugin, ir.TableDef{Name: "Tickets"}, "x"); err == nil {
		t.Error("a plugin read without a grant must be denied")
	}
	// An operator is checked like anyone else: with no grant reaching the
	// anchor the write is refused.
	operator := operatorCtx()
	if err := denied.RunBeforeCreate(operator, ir.TableDef{Name: "ApiKeys"}, map[string]any{}); err == nil {
		t.Error("an operator without a grant must be denied")
	}
}
