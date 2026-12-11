package engine

import (
	"context"
	"fmt"

	"example.com/omni/gen/ir"
	"example.com/omni/workflow"
)

// isTicketLinkTable structurally recognises the TicketLinks shape: a
// `kind` enum plus two FKs into the ticket anchor. Shape, not name, so
// the hook survives renames and never fires on unrelated tables.
func isTicketLinkTable(t ir.TableDef) bool {
	if _, ok := t.FieldsByName["kind"]; !ok {
		return false
	}
	from, ok := t.FieldsByName["from_ticket_id"]
	if !ok || from.References == nil || from.References.Table != ir.TicketAnchorTable {
		return false
	}
	to, ok := t.FieldsByName["to_ticket_id"]
	if !ok || to.References == nil || to.References.Table != ir.TicketAnchorTable {
		return false
	}
	return true
}

// registerTicketLinkGuard validates TicketLinks writes: kind in the
// canonical vocabulary, no self links, both endpoints readable by the
// caller, symmetric kinds stored in canonical (from < to) order. Style
// mirrors registerTicketAnchorGuard.
func registerTicketLinkGuard(t ir.TableDef, anchor ir.TableDef, ds DataSource, h *Hooks, groups GroupResolver) {
	tableName := t.Name
	check := func(ctx context.Context, input map[string]any) error {
		kind, _ := input["kind"].(string)
		if kind == "" {
			return fmt.Errorf("%s: kind is required", tableName)
		}
		lk, ok := workflow.Lookup(kind)
		if !ok {
			return fmt.Errorf("%s: unknown link kind %q", tableName, kind)
		}
		from, _ := input["from_ticket_id"].(string)
		to, _ := input["to_ticket_id"].(string)
		if from == "" || to == "" {
			return fmt.Errorf("%s: from_ticket_id and to_ticket_id are required", tableName)
		}
		if from == to {
			return fmt.Errorf("%s: cannot link a ticket to itself", tableName)
		}
		if lk.Symmetric {
			from, to = workflow.CanonicalEndpoints(from, to, kind)
			input["from_ticket_id"] = from
			input["to_ticket_id"] = to
		}
		// Both endpoints must be readable by the caller, so a link
		// cannot leak existence across groups.
		if groups != nil {
			gids, err := groups(ctx)
			if err != nil {
				return err
			}
			for _, eid := range []string{from, to} {
				row, err := ds.GetByID(ctx, anchor, []string{"group_id"}, eid)
				if err != nil {
					return err
				}
				if row == nil || !contains(gids.Visible, groupIDString(row["group_id"])) {
					return fmt.Errorf("%s: linked ticket %s not found", tableName, eid)
				}
			}
		}
		return nil
	}
	h.BeforeCreate(tableName, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		return check(ctx, input)
	})
	h.BeforeUpdate(tableName, func(ctx context.Context, linkDef ir.TableDef, id any, input map[string]any) error {
		// Endpoint/kind changes re-validate; note-only patches skip
		// when none of the three keys are present.
		if _, ok := input["kind"]; !ok {
			if _, ok := input["from_ticket_id"]; !ok {
				if _, ok := input["to_ticket_id"]; !ok {
					return nil
				}
			}
		}
		// Fill missing endpoints/kind from the stored row so self-link
		// and readability checks still apply to partial patches.
		if _, ok := input["from_ticket_id"]; !ok {
			if row, err := ds.GetByID(ctx, linkDef, []string{"from_ticket_id"}, id); err != nil {
				return err
			} else if row != nil {
				input["from_ticket_id"] = row["from_ticket_id"]
			}
		}
		if _, ok := input["to_ticket_id"]; !ok {
			if row, err := ds.GetByID(ctx, linkDef, []string{"to_ticket_id"}, id); err != nil {
				return err
			} else if row != nil {
				input["to_ticket_id"] = row["to_ticket_id"]
			}
		}
		if _, ok := input["kind"]; !ok {
			if row, err := ds.GetByID(ctx, linkDef, []string{"kind"}, id); err != nil {
				return err
			} else if row != nil {
				input["kind"] = row["kind"]
			}
		}
		return checkPartial(ctx, ds, anchor, tableName, input, groups)
	})
}

func checkPartial(ctx context.Context, ds DataSource, anchor ir.TableDef, tableName string, input map[string]any, groups GroupResolver) error {
	// When the patch carries all three link keys, full validation applies.
	_, hasKind := input["kind"]
	_, hasFrom := input["from_ticket_id"]
	_, hasTo := input["to_ticket_id"]
	if hasKind && hasFrom && hasTo {
		return validateLinkInput(ctx, ds, anchor, tableName, input, groups)
	}
	// Partial patch: validate kind when present, self-link when both
	// endpoints present, canonicalise symmetric kinds when both present.
	if kind, ok := input["kind"].(string); ok && kind != "" {
		if _, known := workflow.Lookup(kind); !known {
			return fmt.Errorf("%s: unknown link kind %q", tableName, kind)
		}
	}
	from, hasF := input["from_ticket_id"].(string)
	to, hasT := input["to_ticket_id"].(string)
	kind, _ := input["kind"].(string)
	if hasF && hasT && from != "" && to != "" {
		if from == to {
			return fmt.Errorf("%s: cannot link a ticket to itself", tableName)
		}
		if kind != "" {
			if lk, ok := workflow.Lookup(kind); ok && lk.Symmetric {
				from, to = workflow.CanonicalEndpoints(from, to, kind)
				input["from_ticket_id"] = from
				input["to_ticket_id"] = to
			}
		}
	}
	return nil
}

func validateLinkInput(ctx context.Context, ds DataSource, anchor ir.TableDef, tableName string, input map[string]any, groups GroupResolver) error {
	kind, _ := input["kind"].(string)
	lk, ok := workflow.Lookup(kind)
	if !ok {
		return fmt.Errorf("%s: unknown link kind %q", tableName, kind)
	}
	from, _ := input["from_ticket_id"].(string)
	to, _ := input["to_ticket_id"].(string)
	if from == to {
		return fmt.Errorf("%s: cannot link a ticket to itself", tableName)
	}
	if lk.Symmetric {
		from, to = workflow.CanonicalEndpoints(from, to, kind)
		input["from_ticket_id"] = from
		input["to_ticket_id"] = to
	}
	if groups != nil {
		gids, err := groups(ctx)
		if err != nil {
			return err
		}
		for _, eid := range []string{from, to} {
			row, err := ds.GetByID(ctx, anchor, []string{"group_id"}, eid)
			if err != nil {
				return err
			}
			if row == nil || !contains(gids.Visible, groupIDString(row["group_id"])) {
				return fmt.Errorf("%s: linked ticket %s not found", tableName, eid)
			}
		}
	}
	return nil
}

// ensure ir import is used when anchor param is only for lookup shape.
var _ = ir.TicketAnchorTable
