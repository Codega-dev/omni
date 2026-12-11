package engine

import (
	"context"
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
	"example.com/omni/ltree"
)

// reparentMoveKey is the reserved input-map key carrying a planned
// subtree move from the BeforeUpdate hook to the write resolver. It is
// never a DSL column, so splitTicketValues and the generic update path
// drop it before building SQL — it only travels inside the hook/resolver
// handoff.
const reparentMoveKey = "__subtree_move__"

// subtreeMove is a planned ltree rewrite: the row at oldPath (its own
// current path) moves under newParentPath ("" = root). strip is
// nlevel(oldPath)-1. table is the physical table holding the path
// column — the anchor for ticket kinds, the table itself otherwise.
type subtreeMove struct {
	Table         ir.TableDef
	OldPath       string
	NewParentPath string
	Strip         int
}

// popSubtreeMove removes a planned move from input, reporting whether
// one was present.
func popSubtreeMove(input map[string]any) (subtreeMove, bool) {
	v, ok := input[reparentMoveKey]
	if !ok {
		return subtreeMove{}, false
	}
	delete(input, reparentMoveKey)
	m, ok := v.(subtreeMove)
	return m, ok
}

// resolveParent fetches the parent row's path and group, rejecting
// unless the caller can read the parent. The error message mirrors the
// generic "not found" so existence does not leak across groups. A nil
// groups resolver skips the membership check (tests without scoping), and
// so does a table with no group_id column: there is no membership to
// check, so group_id is never requested.
func resolveParent(ctx context.Context, ds DataSource, lookup ir.TableDef, parentID string, groups GroupResolver) (parentPath string, err error) {
	cols := []string{"path"}
	_, grouped := lookup.FieldsByName["group_id"]
	if grouped {
		cols = append(cols, "group_id")
	}
	row, err := ds.GetByID(ctx, lookup, cols, parentID)
	if err != nil {
		return "", err
	}
	if row == nil {
		return "", fmt.Errorf("parent %s.%s not found", lookup.Name, parentID)
	}
	path, _ := row["path"].(string)
	if groups == nil || !grouped {
		return path, nil
	}
	gids, err := groups(ctx)
	if err != nil {
		return "", err
	}
	if !contains(gids.Visible, groupIDString(row["group_id"])) {
		return "", fmt.Errorf("parent %s.%s not found", lookup.Name, parentID)
	}
	return path, nil
}

// planReparent plans a parent_id change on row id: it resolves the new
// parent (scoped), rejects cycles, stamps input["path"] with the row's
// own new path, and stashes the subtree rewrite for the resolver to
// execute inside its transaction. lookup is the table holding the path
// (anchor for tickets); store is the physical table to rewrite.
//
// A nil/empty parent_id moves the row to root. When parent_id is absent
// or unchanged, planReparent is a no-op. Sources without SubtreeMover
// keep the legacy "not supported" error — but only when a move was
// actually requested; plain patches never touch this path.
func planReparent(ctx context.Context, ds DataSource, lookup, store ir.TableDef, id any, input map[string]any, groups GroupResolver) error {
	raw, present := input["parent_id"]
	if !present {
		return nil
	}
	newParentID, _ := raw.(string)
	if raw != nil {
		if s, ok := raw.(string); ok {
			newParentID = s
		} else if fmt.Sprint(raw) == "<nil>" || raw == nil {
			newParentID = ""
		} else {
			newParentID = fmt.Sprint(raw)
		}
	}
	idStr := fmt.Sprint(id)
	if newParentID == idStr && newParentID != "" {
		return fmt.Errorf("%s: cannot move under itself", store.Name)
	}
	// Fetch the row's current path (and parent) to detect no-ops.
	curCols := []string{"path", "parent_id"}
	if _, ok := lookup.FieldsByName["group_id"]; ok {
		curCols = append(curCols, "group_id")
	}
	cur, err := ds.GetByID(ctx, lookup, curCols, id)
	if err != nil {
		return err
	}
	if cur == nil {
		// Row missing: let the update's nil-row path report not-found.
		return nil
	}
	curParent := fmt.Sprint(cur["parent_id"])
	if curParent == "<nil>" {
		curParent = ""
	}
	if curParent == newParentID {
		// No move; drop the key so the UPDATE doesn't rewrite parent_id
		// to its own current value needlessly. Keep path untouched.
		delete(input, "parent_id")
		return nil
	}
	oldPath, _ := cur["path"].(string)
	var newParentPath string
	if newParentID != "" {
		pp, err := resolveParent(ctx, ds, lookup, newParentID, groups)
		if err != nil {
			return err
		}
		newParentPath = pp
		// Cycle check: new parent is the row or under it.
		if newParentPath == oldPath || strings.HasPrefix(newParentPath, oldPath+".") {
			return fmt.Errorf("%s: cannot move under itself or a descendant", store.Name)
		}
	}
	newPath, err := ltree.Child(newParentPath, idStr)
	if err != nil {
		return err
	}
	if newPath == "" {
		return fmt.Errorf("%s: computed empty path (parent=%q, id=%s)", store.Name, newParentID, idStr)
	}
	input["path"] = newPath
	strip := 0
	if oldPath != "" {
		strip = len(strings.Split(oldPath, ".")) - 1
		if strip < 0 {
			strip = 0
		}
	}
	if _, ok := ds.(SubtreeMover); !ok {
		return fmt.Errorf("%s: changing parent_id post-create is not supported (reparenting requires descendant path rewrite)", store.Name)
	}
	input[reparentMoveKey] = subtreeMove{Table: store, OldPath: oldPath, NewParentPath: newParentPath, Strip: strip}
	return nil
}
