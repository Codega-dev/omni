package engine

import (
	"context"
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
)

// RegisterCommentVisibility installs the audience row filter on
// TicketComments. It is a row filter, not an ABAC rule, and applies to
// every read path the way @personal does:
//
//   - BeforeList narrows the query (list, aggregates, grouped counts) to
//     rows the caller may see.
//   - AfterRead drops a row the caller may not see as if absent, which
//     covers by-id reads, relation traversal and prefetch.
//   - The subscription gate (commentEventVisible) drops events for a row
//     the subscriber may not see.
//
// A group-audience comment is visible to a caller whose resolved groups
// contain audience_group_id — a Memberships row in that group or in any
// ancestor of it — and always to its own author. An external comment is
// visible to anyone who can read the ticket. A plugin
// caller is unrestricted, as for @personal.
func RegisterCommentVisibility(s ir.Schema, h *Hooks, resolver GroupResolver) {
	if h == nil || resolver == nil {
		return
	}
	if _, ok := hasCommentColumns(s); !ok {
		return
	}
	h.BeforeList(commentsTable, func(ctx context.Context, _ ir.TableDef, opt *ListOptions) error {
		if isPersonalBypass(ctx) {
			return nil
		}
		set, err := resolver(ctx)
		if err != nil {
			return fmt.Errorf("comment visibility: resolve groups: %w", err)
		}
		visible := make([]any, 0, len(set.Visible))
		for _, g := range set.Visible {
			visible = append(visible, g)
		}
		any_ := []Predicate{{Op: OpEq, Column: "audience", Value: audienceExternal}}
		if len(visible) > 0 {
			any_ = append(any_, Predicate{Op: OpIn, Column: "audience_group_id", Value: visible})
		}
		if u, ok := auth.UserFromContext(ctx); ok && u.ID != "" {
			any_ = append(any_, Predicate{Op: OpEq, Column: "author_id", Value: u.ID})
		}
		gate := Predicate{Op: OpOr, Sub: any_}
		switch {
		case opt.Predicate != nil:
			opt.Predicate = &Predicate{Op: OpAnd, Sub: []Predicate{*opt.Predicate, gate}}
		case len(opt.Filter) > 0:
			sub := make([]Predicate, 0, len(opt.Filter)+1)
			for k, v := range opt.Filter {
				if v != nil {
					sub = append(sub, Predicate{Op: OpEq, Column: k, Value: v})
				}
			}
			opt.Predicate = &Predicate{Op: OpAnd, Sub: append(sub, gate)}
			opt.Filter = nil
		default:
			opt.Predicate = &gate
		}
		return nil
	})
	h.AfterRead(commentsTable, func(ctx context.Context, _ ir.TableDef, row map[string]any) error {
		ok, err := commentRowVisible(ctx, resolver, row)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("ticketcomments: not found")
		}
		return nil
	})
}

// commentRowVisible applies the audience rule to one row.
func commentRowVisible(ctx context.Context, resolver GroupResolver, row map[string]any) (bool, error) {
	if isPersonalBypass(ctx) {
		return true, nil
	}
	if fmt.Sprint(row["audience"]) == audienceExternal {
		return true, nil
	}
	if u, ok := auth.UserFromContext(ctx); ok && u.ID != "" && ownerIDString(row["author_id"]) == u.ID {
		return true, nil
	}
	gid := ownerIDString(row["audience_group_id"])
	if gid == "" {
		return false, nil
	}
	set, err := resolver(ctx)
	if err != nil {
		return false, fmt.Errorf("comment visibility: resolve groups: %w", err)
	}
	return contains(set.Visible, gid), nil
}

// commentEventVisible is the subscription half of the audience filter: an
// event for a ticket comment reaches only a subscriber who may read that
// comment. The row is refetched by id with the subscriber's context; a
// delete event (the row is gone, only its id leaks) passes on the group
// gate alone, any other event with no row is dropped.
func (b *schemaBuilder) commentEventVisible(ctx context.Context, e eventbus.Event) bool {
	if e.ResourceType != strings.ToLower(commentsTable) || b.groups == nil {
		return true
	}
	t, ok := b.s.Tables[commentsTable]
	if !ok {
		return true
	}
	if _, has := t.FieldsByName["audience"]; !has || isPersonalBypass(ctx) {
		return true
	}
	if e.ResourceID == "" || b.ds == nil {
		return false
	}
	row, err := b.ds.GetByID(ctx, t, []string{"id", "audience", "audience_group_id", "author_id"}, e.ResourceID)
	if err != nil {
		return false
	}
	if row == nil {
		return strings.HasSuffix(e.EventType, ".deleted")
	}
	vis, err := commentRowVisible(ctx, b.groups, row)
	return err == nil && vis
}
