package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
)

const (
	commentsTable    = "TicketComments"
	attachmentsTable = "TicketAttachments"

	audienceGroup    = "group"
	audienceExternal = "external"
)

// externalImmutableColumns are the comment columns frozen once an external
// comment exists: it was sent to an outside party, so what it said, to whom
// and from whom cannot be rewritten. The resolution columns stay editable.
var externalImmutableColumns = []string{
	"body", "audience", "audience_group_id", "parent_id",
	"author_id", "author_name", "author_address",
}

// hasCommentColumns reports whether s carries the TicketComments shape
// these hooks key on, so a schema without it (tests, older fragments)
// registers nothing.
func hasCommentColumns(s ir.Schema) (ir.TableDef, bool) {
	t, ok := s.Tables[commentsTable]
	if !ok {
		return t, false
	}
	_, ok = t.FieldsByName["audience"]
	return t, ok
}

// registerCommentHooks installs the engine's own row hooks for ticket
// comments and their attachments:
//
//   - audience stamping: a group-audience comment with no audience_group_id
//     takes the ticket's group_id; an external comment may not carry a
//     group; a group must be the ticket's group or beneath it (Groups.path).
//   - parent_id must name a comment of the same ticket.
//   - resolution stamps resolved_by/resolved_at from the caller and
//     clears both when it is cleared.
//   - an external comment is immutable apart from the resolution columns.
//   - a plugin-kind caller may post notes only: audience = external is
//     refused on insert unless author_id is nil/empty and author_address is
//     set (outside-party exception); always refused on update.
//   - TicketAttachments.comment_id must name a comment of the same ticket.
func registerCommentHooks(s ir.Schema, ds DataSource, h *Hooks) {
	comments, ok := hasCommentColumns(s)
	if !ok || ds == nil {
		return
	}
	tickets, hasTickets := s.Tables[ir.TicketAnchorTable]
	groups, hasGroups := s.Tables["Groups"]
	c := commentGuard{ds: ds, comments: comments, tickets: tickets, hasTickets: hasTickets, groups: groups, hasGroups: hasGroups}

	h.BeforeCreate(commentsTable, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		return c.beforeCreate(ctx, input)
	})
	h.BeforeUpdate(commentsTable, func(ctx context.Context, _ ir.TableDef, id any, input map[string]any) error {
		return c.beforeUpdate(ctx, id, input)
	})
	registerCommentMentions(s, ds, h)

	if att, ok := s.Tables[attachmentsTable]; ok {
		if _, has := att.FieldsByName["comment_id"]; has {
			h.BeforeCreate(attachmentsTable, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
				return c.attachmentOnTicket(ctx, input["comment_id"], input["ticket_id"])
			})
			h.BeforeUpdate(attachmentsTable, func(ctx context.Context, t ir.TableDef, id any, input map[string]any) error {
				cid, present := input["comment_id"]
				if !present {
					return nil
				}
				ticketID, ok := input["ticket_id"]
				if !ok {
					cur, err := ds.GetByID(ctx, t, []string{"ticket_id"}, id)
					if err != nil {
						return fmt.Errorf("ticket attachment: read row: %w", err)
					}
					if cur == nil {
						return nil
					}
					ticketID = cur["ticket_id"]
				}
				return c.attachmentOnTicket(ctx, cid, ticketID)
			})
		}
	}
}

type commentGuard struct {
	ds         DataSource
	comments   ir.TableDef
	tickets    ir.TableDef
	hasTickets bool
	groups     ir.TableDef
	hasGroups  bool
}

func isNilValue(v any) bool {
	return v == nil || ownerIDString(v) == ""
}

func (c commentGuard) beforeCreate(ctx context.Context, input map[string]any) error {
	audience := audienceGroup
	if v, ok := input["audience"]; ok && v != nil {
		audience = fmt.Sprint(v)
	}
	input["audience"] = audience

	// Outside-party exception: a plugin-kind caller may write an external comment
	// only when author_id is nil/empty (per isNilValue) and author_address is a
	// non-empty string after trimming whitespace. A strict string assertion is
	// used so an explicit nil or a non-string value never qualifies.
	skipRefusal := false
	if audience == audienceExternal {
		if u, ok := auth.UserFromContext(ctx); ok && u.Kind == "plugin" {
			if isNilValue(input["author_id"]) {
				if addr, ok := input["author_address"].(string); ok && strings.TrimSpace(addr) != "" {
					skipRefusal = true
				}
			}
		}
	}

	if !skipRefusal {
		if err := refuseExternalFromPlugin(ctx, audience); err != nil {
			return err
		}
	}
	ticketID := ownerIDString(input["ticket_id"])

	switch audience {
	case audienceExternal:
		if !isNilValue(input["audience_group_id"]) {
			return fmt.Errorf("ticket comment: an external comment carries no audience_group_id")
		}
		delete(input, "audience_group_id")
	default:
		ticketGroup, err := c.ticketGroup(ctx, ticketID)
		if err != nil {
			return err
		}
		if isNilValue(input["audience_group_id"]) {
			if ticketGroup != "" {
				input["audience_group_id"] = ticketGroup
			}
		} else if err := c.groupWithin(ctx, ownerIDString(input["audience_group_id"]), ticketGroup); err != nil {
			return err
		}
	}
	if !isNilValue(input["parent_id"]) {
		if err := c.parentOnTicket(ctx, input["parent_id"], ticketID); err != nil {
			return err
		}
	}
	if r, ok := input["resolution"]; ok && !isNilValue(r) {
		stampResolution(ctx, input)
	} else {
		delete(input, "resolved_by")
		delete(input, "resolved_at")
	}
	return nil
}

func (c commentGuard) beforeUpdate(ctx context.Context, id any, input map[string]any) error {
	cur, err := c.ds.GetByID(ctx, c.comments, AllColumns(c.comments), id)
	if err != nil {
		return fmt.Errorf("ticket comment: read row: %w", err)
	}
	if cur == nil {
		return nil
	}
	curAudience := fmt.Sprint(cur["audience"])
	audience := curAudience
	if v, ok := input["audience"]; ok && v != nil {
		audience = fmt.Sprint(v)
	}
	if curAudience == audienceExternal || audience == audienceExternal {
		if err := refuseExternalFromPlugin(ctx, audienceExternal); err != nil {
			return err
		}
	}
	if curAudience == audienceExternal {
		for _, col := range externalImmutableColumns {
			v, present := input[col]
			if !present {
				continue
			}
			if ownerIDString(v) != ownerIDString(cur[col]) {
				return fmt.Errorf("ticket comment: %s of an external comment cannot change once sent", col)
			}
		}
	}

	ticketID := ownerIDString(cur["ticket_id"])
	if v, ok := input["ticket_id"]; ok {
		ticketID = ownerIDString(v)
	}
	switch audience {
	case audienceExternal:
		if v, ok := input["audience_group_id"]; ok && !isNilValue(v) {
			return fmt.Errorf("ticket comment: an external comment carries no audience_group_id")
		}
		if !isNilValue(cur["audience_group_id"]) {
			input["audience_group_id"] = nil
		}
	default:
		_, groupGiven := input["audience_group_id"]
		if groupGiven && !isNilValue(input["audience_group_id"]) {
			ticketGroup, err := c.ticketGroup(ctx, ticketID)
			if err != nil {
				return err
			}
			if err := c.groupWithin(ctx, ownerIDString(input["audience_group_id"]), ticketGroup); err != nil {
				return err
			}
		} else if groupGiven || isNilValue(cur["audience_group_id"]) {
			// Cleared (or never stamped): fall back to the ticket's group.
			ticketGroup, err := c.ticketGroup(ctx, ticketID)
			if err != nil {
				return err
			}
			if ticketGroup != "" {
				input["audience_group_id"] = ticketGroup
			}
		}
	}
	if v, ok := input["parent_id"]; ok && !isNilValue(v) {
		if err := c.parentOnTicket(ctx, v, ticketID); err != nil {
			return err
		}
	}
	if r, ok := input["resolution"]; ok {
		if isNilValue(r) {
			input["resolution"] = nil
			input["resolved_by"] = nil
			input["resolved_at"] = nil
		} else {
			stampResolution(ctx, input)
		}
	}
	return nil
}

// stampResolution sets resolved_by/resolved_at from the caller; a caller
// cannot name who resolved a comment.
func stampResolution(ctx context.Context, input map[string]any) {
	input["resolved_at"] = time.Now().UTC()
	if u, ok := auth.UserFromContext(ctx); ok && u.ID != "" {
		input["resolved_by"] = u.ID
	} else {
		input["resolved_by"] = nil
	}
}

// refuseExternalFromPlugin enforces the rule that external comments require
// an outside party (author_id nil/empty, author_address set). A plugin-kind
// caller is refused on insert when those conditions are not met, and always
// refused on update when audience is external.
func refuseExternalFromPlugin(ctx context.Context, audience string) error {
	if audience != audienceExternal {
		return nil
	}
	if u, ok := auth.UserFromContext(ctx); ok && u.Kind == "plugin" {
		return fmt.Errorf("ticket comment: plugins post notes only — a plugin-kind user may not write a comment with audience = external")
	}
	return nil
}

// ticketGroup returns the group_id of the named ticket.
func (c commentGuard) ticketGroup(ctx context.Context, ticketID string) (string, error) {
	if ticketID == "" || !c.hasTickets {
		return "", nil
	}
	row, err := c.ds.GetByID(ctx, c.tickets, []string{"id", "group_id"}, ticketID)
	if err != nil {
		return "", fmt.Errorf("ticket comment: read ticket: %w", err)
	}
	if row == nil {
		return "", fmt.Errorf("ticket comment: ticket %s not found", ticketID)
	}
	return ownerIDString(row["group_id"]), nil
}

// groupWithin refuses a group that is neither ancestor nor a descendant of
// ancestor (Groups.path prefix). An unknown ticket group skips the check.
func (c commentGuard) groupWithin(ctx context.Context, group, ancestor string) error {
	if ancestor == "" || group == ancestor || !c.hasGroups {
		return nil
	}
	g, err := c.ds.GetByID(ctx, c.groups, []string{"id", "path"}, group)
	if err != nil {
		return fmt.Errorf("ticket comment: read audience group: %w", err)
	}
	a, err := c.ds.GetByID(ctx, c.groups, []string{"id", "path"}, ancestor)
	if err != nil {
		return fmt.Errorf("ticket comment: read ticket group: %w", err)
	}
	if g == nil {
		return fmt.Errorf("ticket comment: audience group %s not found", group)
	}
	if a != nil {
		gp, ap := fmt.Sprint(g["path"]), fmt.Sprint(a["path"])
		if ap != "" && strings.HasPrefix(gp, ap+".") {
			return nil
		}
	}
	return fmt.Errorf("ticket comment: audience group %s is neither the ticket's group nor beneath it", group)
}

// parentOnTicket refuses a parent comment on another ticket.
func (c commentGuard) parentOnTicket(ctx context.Context, parent any, ticketID string) error {
	row, err := c.ds.GetByID(ctx, c.comments, []string{"id", "ticket_id"}, parent)
	if err != nil {
		return fmt.Errorf("ticket comment: read parent: %w", err)
	}
	if row == nil {
		return fmt.Errorf("ticket comment: parent comment %s not found", ownerIDString(parent))
	}
	if ownerIDString(row["ticket_id"]) != ticketID {
		return fmt.Errorf("ticket comment: parent comment %s belongs to another ticket", ownerIDString(parent))
	}
	return nil
}

// attachmentOnTicket refuses an attachment whose comment_id names a
// comment of a different ticket.
func (c commentGuard) attachmentOnTicket(ctx context.Context, commentID, ticketID any) error {
	if isNilValue(commentID) {
		return nil
	}
	row, err := c.ds.GetByID(ctx, c.comments, []string{"id", "ticket_id"}, commentID)
	if err != nil {
		return fmt.Errorf("ticket attachment: read comment: %w", err)
	}
	if row == nil {
		return fmt.Errorf("ticket attachment: comment %s not found", ownerIDString(commentID))
	}
	if ownerIDString(row["ticket_id"]) != ownerIDString(ticketID) {
		return fmt.Errorf("ticket attachment: comment %s belongs to another ticket", ownerIDString(commentID))
	}
	return nil
}
