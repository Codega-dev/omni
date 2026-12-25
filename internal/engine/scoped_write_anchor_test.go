package engine

import (
	"context"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// Anchoring tests (Epic 1187.1, criterion 3): a fake WriteScope anchors
// group_id writes at the row's group (old and new on a move). The caller
// is a member of A and B but holds write only in A; a root grant reaches
// everywhere.

type anchorScope struct {
	rowGroup map[string]string // id -> group path
}

func (s anchorScope) TargetPaths(_ context.Context, table string, id any, values map[string]any) ([]string, error) {
	if id != nil {
		if p, ok := s.rowGroup[id.(string)]; ok {
			return []string{p}, nil
		}
	}
	if g, ok := values["group_id"].(string); ok && g != "" {
		return []string{g}, nil
	}
	return nil, nil
}

// grantsIn allows write/delete only when the target path is inside one
// of the granted roots (or empty, table-level).
func grantsIn(roots ...string) *permissions.Engine {
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		if q.TargetPath == "" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
		}
		for _, r := range roots {
			if q.TargetPath == r || len(q.TargetPath) > len(r) && q.TargetPath[:len(r)+1] == r+"." {
				return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
			}
		}
		return nil, nil
	})
}

func TestWriteScopeAnchorsAtRowGroupForEveryCaller(t *testing.T) {
	eng := grantsIn("system.a")
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, anchorScope{rowGroup: map[string]string{
		"row-a": "system.a", "row-b": "system.b", "row-child": "system.a.child",
	}}, nil, ir.Schema{})
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u-ab", Kind: "human"})
	inv := ir.TableDef{Name: "Invoices"}

	if err := h.RunBeforeUpdate(ctx, inv, "row-b", map[string]any{"amount": 2}); err == nil {
		t.Error("update of a B row with an A-only grant must be refused")
	}
	if err := h.RunBeforeDelete(ctx, inv, "row-b"); err == nil {
		t.Error("delete of a B row with an A-only grant must be refused")
	}
	if err := h.RunBeforeUpdate(ctx, inv, "row-a", map[string]any{"amount": 2}); err != nil {
		t.Errorf("update of an A row: %v", err)
	}
	if err := h.RunBeforeDelete(ctx, inv, "row-a"); err != nil {
		t.Errorf("delete of an A row: %v", err)
	}
	if err := h.RunBeforeUpdate(ctx, inv, "row-child", map[string]any{"amount": 2}); err != nil {
		t.Errorf("update of a child of A: %v", err)
	}
	if err := h.RunBeforeDelete(ctx, inv, "row-child"); err != nil {
		t.Errorf("delete of a child of A: %v", err)
	}
	if err := h.RunBeforeCreate(ctx, inv, map[string]any{"group_id": "system.b"}); err == nil {
		t.Error("create naming group B with an A-only grant must be refused")
	}
	if err := h.RunBeforeCreate(ctx, inv, map[string]any{"group_id": "system.a"}); err != nil {
		t.Errorf("create naming group A: %v", err)
	}
	if err := h.RunBeforeCreate(ctx, inv, map[string]any{}); err != nil {
		t.Errorf("create naming no group keeps the table-level check: %v", err)
	}
}

func TestWriteScopeRootGrantReachesAllGroups(t *testing.T) {
	eng := grantsIn("system")
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, anchorScope{rowGroup: map[string]string{
		"row-a": "system.a", "row-b": "system.b",
	}}, nil, ir.Schema{})
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u-root", Kind: "human"})
	inv := ir.TableDef{Name: "Invoices"}
	for _, id := range []string{"row-a", "row-b"} {
		if err := h.RunBeforeUpdate(ctx, inv, id, map[string]any{"amount": 2}); err != nil {
			t.Errorf("root grant update %s: %v", id, err)
		}
		if err := h.RunBeforeDelete(ctx, inv, id); err != nil {
			t.Errorf("root grant delete %s: %v", id, err)
		}
	}
	if err := h.RunBeforeCreate(ctx, inv, map[string]any{"group_id": "system.b"}); err != nil {
		t.Errorf("root grant create naming B: %v", err)
	}
}

func TestWriteScopePluginNeedsGrantAtRowGroup(t *testing.T) {
	// A plugin whose Visible set is every group still needs a grant
	// reaching the row's group.
	eng := grantsIn("system.a")
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, anchorScope{rowGroup: map[string]string{
		"row-a": "system.a", "row-b": "system.b",
	}}, nil, ir.Schema{})
	plugin := auth.WithUser(context.Background(), auth.User{ID: "p1", Kind: "plugin"})
	inv := ir.TableDef{Name: "Invoices"}
	if err := h.RunBeforeUpdate(plugin, inv, "row-b", map[string]any{"amount": 2}); err == nil {
		t.Error("plugin update of a B row with an A-only grant must be refused")
	}
	if err := h.RunBeforeUpdate(plugin, inv, "row-a", map[string]any{"amount": 2}); err != nil {
		t.Errorf("plugin update of an A row: %v", err)
	}
}
