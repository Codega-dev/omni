package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// TicketColumnActions is the single decision table for ticket updates:
// which anchor column's change requires which permission action. Every
// update path consults this table and no other copy of the mapping
// exists.
var TicketColumnActions = map[string]string{
	"state_id":      permissions.ActionTransition,
	"assignee_id":   permissions.ActionAssign,
	"owner_user_id": permissions.ActionChangeOwner,
}

// isTicketUpdateTable reports whether t carries ticket identity: the
// shared anchor itself or a flattened ticket-kind def. Plain tables
// return false.
func isTicketUpdateTable(t ir.TableDef) bool {
	if t.Name == ir.TicketAnchorTable {
		return true
	}
	return isTicketFlat(t)
}

// canonicalTicketValue normalizes a stored or patch value for the
// "did this column actually change" comparison. Values that bypass
// PgxSource's normalization may still arrive as [16]byte while patches
// carry strings; comparing Sprint forms directly would report a change
// on every update. UUIDScalar canonicalizes both shapes to the same
// string.
func canonicalTicketValue(v any) string {
	if v == nil {
		return ""
	}
	if s, _ := UUIDScalar.Serialize(v).(string); s != "" {
		return s
	}
	s := fmt.Sprint(v)
	if s == "<nil>" {
		return ""
	}
	return s
}

// ticketColumnOrder fixes the decision-table iteration order so the
// required-action list is deterministic (map order is not).
var ticketColumnOrder = []string{"state_id", "assignee_id", "owner_user_id"}

// TicketUpdateRequiredActions decides which permission actions an update
// patch needs. stored is the current row (nil when the row was not found —
// then every present column counts as a change). A column whose patch value
// equals the stored value is not a change. Each changed ticket column
// requires its mapped action; any other changed column requires write. An
// empty patch requires write so an empty update cannot become a free read
// of the returned row.
func TicketUpdateRequiredActions(patch map[string]any, stored map[string]any) (ticketActions []string, needsWrite bool) {
	hasTicketChange := false
	for _, col := range ticketColumnOrder {
		action := TicketColumnActions[col]
		v, present := patch[col]
		if !present {
			continue
		}
		if v == nil && (stored == nil || stored[col] == nil) {
			continue
		}
		if stored != nil && canonicalTicketValue(v) == canonicalTicketValue(stored[col]) {
			continue
		}
		ticketActions = append(ticketActions, action)
		hasTicketChange = true
	}
	hasOther := false
	for col := range patch {
		if col == "id" || col == "path" || col == "kind" {
			continue
		}
		if _, ok := TicketColumnActions[col]; ok {
			continue
		}
		hasOther = true
		break
	}
	needsWrite = hasOther || !hasTicketChange
	return ticketActions, needsWrite
}

// authorizeTicketUpdate enforces the ticket action table for one update:
// every required action must authorize on the ticket's own resource (the
// table's lower-cased name — the kind for typed mutations, "tickets" for
// the anchor). Creates stay write-only and never reach here. A denial is
// recorded by authorize itself; a denied state move additionally lands in
// TicketLog with status denied (best-effort, never masking the denial).
// The decision itself is decideTicketUpdate, which _access calls directly.
func authorizeTicketUpdate(ctx context.Context, eng *permissions.Engine, rec *auditRecorder, scope WriteScope, s ir.Schema, ds DataSource, t ir.TableDef, id any, patch map[string]any) error {
	var stored map[string]any
	if ds != nil && id != nil {
		if row, err := ds.GetByID(ctx, t, AllColumns(t), id); err == nil {
			stored = row
		}
	}
	ticketActions, needsWrite := TicketUpdateRequiredActions(patch, stored)
	if ownerChangeNeedsPerson(ctx, ticketActions) {
		const msg = "changing a ticket's owner needs the person themself; an agent or a plugin cannot do it"
		rec.recordDenial(ctx, "deny", strings.ToLower(t.Name), msg)
		return fmt.Errorf("%s", msg)
	}
	var required []string
	if needsWrite {
		required = append(required, permissions.ActionWrite)
	}
	required = append(required, ticketActions...)
	for _, action := range required {
		if err := authorizeWriteCond(ctx, eng, rec, scope, ds, t, action, "update", id, patch); err != nil {
			if action == permissions.ActionTransition {
				var from string
				if stored != nil {
					from = canonicalTicketValue(stored["state_id"])
				}
				recordTicketLogDenied(s, ds, id, ticketGroupID(stored), ticketMoveOutcome{
					from:    from,
					to:      canonicalTicketValue(patch["state_id"]),
					actorID: moveActorID(ctx), agent: moveAgentID(ctx),
					message: "not authorized to transition ticket",
					status:  "denied",
				})
			}
			return err
		}
	}
	return nil
}

// ownerChangeNeedsPerson reports whether the update changes the owner while
// the caller is an agent or a plugin. Changing the owner is one of the two
// things that need a person by hand, whatever the person an agent acts for
// may do. It is checked before the change_owner permission, which still
// applies after it, and _access asks it too, so both give one answer.
func ownerChangeNeedsPerson(ctx context.Context, ticketActions []string) bool {
	for _, action := range ticketActions {
		if action == permissions.ActionChangeOwner {
			u, _ := auth.UserFromContext(ctx)
			return u.Kind != "human" || u.Agent() != ""
		}
	}
	return false
}

// decideTicketUpdate is the recording-free decision behind
// authorizeTicketUpdate: every required action of the patch against the
// stored row must be granted. It records no denial and files no
// TicketLog row, so _access can ask it without side effects.
func decideTicketUpdate(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, id any, patch map[string]any) bool {
	var stored map[string]any
	if ds != nil && id != nil {
		if row, err := ds.GetByID(ctx, t, AllColumns(t), id); err == nil {
			stored = row
		}
	}
	return decideTicketUpdateWithStored(ctx, eng, scope, ds, t, id, patch, stored)
}

func decideTicketUpdateWithStored(ctx context.Context, eng *permissions.Engine, scope WriteScope, ds DataSource, t ir.TableDef, id any, patch map[string]any, stored map[string]any) bool {
	ticketActions, needsWrite := TicketUpdateRequiredActions(patch, stored)
	if ownerChangeNeedsPerson(ctx, ticketActions) {
		return false
	}
	var required []string
	if needsWrite {
		required = append(required, permissions.ActionWrite)
	}
	required = append(required, ticketActions...)
	var groupID any
	if stored != nil {
		groupID = stored["group_id"]
	}
	for _, action := range required {
		ok, err := authorizeWriteDecisionCachedForRow(ctx, eng, scope, ds, t, action, "update", id, patch, groupID)
		if err != nil || !ok {
			return false
		}
	}
	return true
}

// ticketMoveOutcome is what one decided ticket move files in TicketLog:
// an allowed move after its write (status ok) or a denied one (status
// denied, including the coarse permission denial and the step-3 lost
// race). data carries guard_result only when a guard denied, and agent
// when an agent acted for the caller.
type ticketMoveOutcome struct {
	transition  string // the deciding edge's name, "" when none decided it
	from        string // from state id, "" when unknown (e.g. create)
	to          string // to state id, "" when unknown
	actorID     string // the caller, "" when none (anonymous callers)
	agent       string // the agent acting for the caller, "" when by hand
	message     string
	status      string // "ok" or "denied"
	guardResult string // the guard's denial text, "" when no guard denied
}

// moveActorID reports the caller's user id for TicketLog actor_id: the
// authenticated user, or "" for anonymous
// callers (the column stays null).
func moveActorID(ctx context.Context) string {
	if u, ok := auth.UserFromContext(ctx); ok {
		return u.ID
	}
	return ""
}

// moveAgentID reports the agent acting for the caller for TicketLog
// data.agent: the plugin's user id under a delegated token, or
// "client:<name>" for an AI client, or "" when the person is by hand.
func moveAgentID(ctx context.Context) string {
	if u, ok := auth.UserFromContext(ctx); ok {
		return u.Agent()
	}
	return ""
}

// ticketGroupID normalizes a row's group_id for TicketLog group_id.
func ticketGroupID(row map[string]any) string {
	if row == nil {
		return ""
	}
	return groupIDString(row["group_id"])
}

// recordTicketLogDenied files a best-effort TicketLog row for one
// decided ticket move: kind transition, carrying the transition name,
// the from/to states, the caller, the agent acting for the caller when
// there is one, and the guard result when a guard denied. Schemas without
// a TicketLog table skip it; any insert failure is dropped so the
// outcome itself is never masked.
func recordTicketLogDenied(s ir.Schema, ds DataSource, ticketID any, groupID string, outcome ticketMoveOutcome) {
	if ds == nil {
		return
	}
	tl, ok := s.Tables["TicketLog"]
	if !ok {
		return
	}
	idStr := auditIDString(ticketID)
	if idStr == "" {
		return
	}
	status := outcome.status
	if status == "" {
		status = "denied"
	}
	vals := map[string]any{
		"id":        uuid.NewString(),
		"ticket_id": idStr,
		"kind":      "transition",
		"status":    status,
		"message":   outcome.message,
	}
	if outcome.transition != "" {
		vals["transition"] = outcome.transition
	}
	if outcome.from != "" {
		vals["from_state_id"] = outcome.from
	}
	if outcome.to != "" {
		vals["to_state_id"] = outcome.to
	}
	if outcome.actorID != "" {
		vals["actor_id"] = outcome.actorID
	}
	if groupID != "" {
		vals["group_id"] = groupID
	}
	if outcome.guardResult != "" || outcome.agent != "" {
		data := map[string]any{}
		if outcome.guardResult != "" {
			data["guard_result"] = outcome.guardResult
		}
		if outcome.agent != "" {
			data["agent"] = outcome.agent
		}
		if raw, err := json.Marshal(data); err == nil {
			vals["data"] = string(raw)
		}
	}
	tctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = ds.Insert(tctx, tl, vals, []string{"id"})
}
