package engine

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/workflow"
)

// Ticket state moves are validated server-side, in a built-in hook, so
// every client in every language gets the same answer: a move stays the
// ordinary update mutation, and the server refuses one that breaks the
// workflow. Changing state_id needs the transition permission first (the
// wildcard permission hook runs ahead of this table-specific one); the
// rules below narrow it and never grant.
//
// The five move rules, checked on an update whose patch changes state_id
// (a value equal to the stored one is not a change):
//
//  1. Same workflow — the target state belongs to the ticket's workflow:
//     the state's template_id equals the ticket's template_id when the
//     ticket has one, otherwise the state's ticket_kind equals the
//     ticket's kind.
//  2. An edge exists — at least one WorkflowTransitions row runs from the
//     stored state to the target.
//  3. The caller is admitted — the edge's roles admit the caller: an
//     empty list admits anyone; kind:human / kind:plugin admit a caller
//     of that account kind; any other entry admits a caller holding a
//     role of that name in the ticket's group, an ancestor of it, or the
//     root system group (the resolvePermissionsSQL reach rule).
//  4. The guard passes — workflow.Eval(edge.guard, ctx) allows. An empty
//     guard allows.
//  5. No trap — the target may not be a computer state (turn = computer)
//     that is not terminal (state_type not done or dropped) and has an
//     empty handler.
//
// One kind is decided nowhere near the workflow, and its state changes
// never arrive as an ordinary update: kind accessrequests. A request is
// decided by its approval routes — POST /accessrequests/approve or
// /accessrequests/deny — which write the membership, grant or role and
// then move the row. An update that changes state_id on an
// accessrequest is refused (see checkAccessRequestMove), whoever the
// caller is, because the mutation cannot carry the approver's mode and
// role: the ticket would read approved with nothing granted.
//
// With several transitions between the same two states the move is
// allowed when any one of them passes rules 3 and 4. Every caller —
// operator or not — is held to all five rules. On create
// only rules 1 and 5 apply to the starting state; a ticket may be filed
// into any state of its own workflow.
//
// **invariant:** a read failure while building the guard context denies
// with a message — it never allows.
//
// **invariant:** a request in state `approved` was put there by the
// materialiser in cmd/omni/accessrequests.go — approval is the only
// write that moves a request out of `requested`, so the state says a
// grant exists.

// moveDenied is a rule denial. Error() is the client-facing message,
// which always names the rule that refused the move.
type moveDenied struct{ msg string }

func (e *moveDenied) Error() string { return e.msg }

// ticketCheckedStateKey is the reserved input-map key carrying the
// state the move hook checked, from the BeforeUpdate hook to the write
// resolver. The resolver pops it before writing and the anchor UPDATE
// carries AND state_id = <checked id>, so two movers that both read
// state A cannot both succeed. Never a DSL column: splitTicketValues
// and the generic update path only forward known columns, and the
// resolver pops this first.
const ticketCheckedStateKey = "__checked_state_id__"

// popTicketCheckedState removes the checked state from the input,
// reporting whether one was present.
func popTicketCheckedState(input map[string]any) (string, bool) {
	v, ok := input[ticketCheckedStateKey]
	if !ok {
		return "", false
	}
	delete(input, ticketCheckedStateKey)
	s, _ := v.(string)
	if s == "" {
		s = fmt.Sprint(v)
	}
	return s, true
}

// ticketTransitionKey is the reserved input-map key carrying the
// admitting edge's name from the BeforeUpdate hook to the write
// resolver. The resolver pops it and files the allowed TicketLog row
// after the write.
const ticketTransitionKey = "__checked_transition__"

// popTicketTransition removes the deciding edge name from the input,
// reporting whether the move hook decided this write.
func popTicketTransition(input map[string]any) (string, bool) {
	v, ok := input[ticketTransitionKey]
	if !ok {
		return "", false
	}
	delete(input, ticketTransitionKey)
	s, _ := v.(string)
	return s, true
}

// recordTicketMoveAllowed files the ok TicketLog row after a decided
// move's write commits: the transition's name, from and to state ids,
// the caller, and "moved to <state name> via <transition name>".
// Best-effort like every TicketLog write; a state-name lookup failure
// falls back to the id and never changes the outcome.
func recordTicketMoveAllowed(ctx context.Context, s ir.Schema, ds DataSource, id any, groupID, from, to, edge string) {
	recordTicketLogDenied(s, ds, id, groupID, ticketMoveOutcome{
		transition: edge, from: from, to: to, actorID: moveActorID(ctx), agent: moveAgentID(ctx),
		message: fmt.Sprintf("moved to %s via %s", moveStateName(ctx, s, ds, to), edge),
		status:  "ok"})
}

// moveStateName resolves a state id to its display name for log
// messages, falling back to the id when it cannot be resolved.
func moveStateName(ctx context.Context, s ir.Schema, ds DataSource, stateID string) string {
	if stateID == "" {
		return ""
	}
	if ws, ok := s.Tables["WorkflowStates"]; ok {
		if row, err := ds.GetByID(ctx, ws, moveTableCols(ws, "name"), stateID); err == nil && row != nil {
			if n, _ := row["name"].(string); n != "" {
				return n
			}
		}
	}
	return stateID
}

// requireTicketTakeAssignee rejects ifUnassigned: true unless the patch
// names the user taking the ticket. An absent or null assigneeId is
// not a take; the argument must be paired with the assignment it
// guards.
func requireTicketTakeAssignee(values map[string]any) error {
	if v, ok := values["assignee_id"]; ok && canonicalTicketValue(v) != "" {
		return nil
	}
	return errors.New("ifUnassigned needs assigneeId in the input")
}

// ticketMovedRefusal files the denied TicketLog row and returns the
// lost-race error for a conditional write whose checked state has
// changed.
func ticketMovedRefusal(ctx context.Context, s ir.Schema, ds DataSource, id any, cur, values map[string]any, checked, edge string) error {
	msg := fmt.Sprintf("ticket %v moved since it was read; nothing was written", id)
	recordTicketLogDenied(s, ds, id, ticketGroupID(cur), ticketMoveOutcome{
		transition: edge, from: checked, to: canonicalTicketValue(values["state_id"]),
		actorID: moveActorID(ctx), agent: moveAgentID(ctx), message: msg, status: "denied"})
	return errors.New(msg)
}

// updateTicketAnchorRow writes the anchor half of a ticket update. When
// the move hook checked a state, the write is conditional on it via the
// CheckedUpdater capability; a source without it falls back to a plain
// update. A conditional write that matches no row while the ticket
// still exists is the lost race: the mutation fails with the moved
// message, files one denied TicketLog row for the step-3 refusal, and
// writes nothing else. A ticket that no longer exists keeps the
// historical nil-row outcome.
func updateTicketAnchorRow(ctx context.Context, s ir.Schema, ds DataSource, t ir.TableDef, id any, values map[string]any, returningCols []string, checked, edge string, hasChecked bool) (map[string]any, error) {
	return updateTicketAnchorRowIfUnassigned(ctx, s, ds, t, id, values, returningCols, checked, edge, hasChecked, false)
}

// updateTicketAnchorRowIfUnassigned is updateTicketAnchorRow plus the
// ifUnassigned take condition. With ifUnassigned true, the write is a
// null-safe compare-and-set on assignee_id IS NULL, combined with the
// checked state when the move hook checked one; a source without
// MatchUpdater falls back like a source without CheckedUpdater. When
// the write does not apply, the moved refusal wins if the state
// changed, otherwise the ticket is already assigned. Nothing is
// written in either refusal.
func updateTicketAnchorRowIfUnassigned(ctx context.Context, s ir.Schema, ds DataSource, t ir.TableDef, id any, values map[string]any, returningCols []string, checked, edge string, hasChecked, ifUnassigned bool) (map[string]any, error) {
	if ifUnassigned {
		if mu, ok := ds.(MatchUpdater); ok {
			match := map[string]any{"assignee_id": nil}
			if hasChecked {
				if checked == "" {
					match["state_id"] = nil
				} else {
					match["state_id"] = checked
				}
			}
			row, err := mu.UpdateMatching(ctx, t, id, values, returningCols, match)
			if err != nil {
				return nil, err
			}
			if row != nil {
				return row, nil
			}
			cur, err := ds.GetByID(ctx, t, moveTableCols(t, "id", "group_id", "state_id", "assignee_id"), id)
			if err != nil {
				return nil, err
			}
			if cur == nil {
				return nil, nil
			}
			if hasChecked && canonicalTicketValue(cur["state_id"]) != checked {
				return nil, ticketMovedRefusal(ctx, s, ds, id, cur, values, checked, edge)
			}
			return nil, fmt.Errorf("ticket %v is already assigned; nothing was written", id)
		}
	}
	if hasChecked {
		if cu, ok := ds.(CheckedUpdater); ok {
			row, err := cu.UpdateChecked(ctx, t, id, values, returningCols, "state_id", checked)
			if err != nil {
				return nil, err
			}
			if row != nil {
				return row, nil
			}
			cur, err := ds.GetByID(ctx, t, moveTableCols(t, "id", "group_id"), id)
			if err != nil {
				return nil, err
			}
			if cur != nil {
				return nil, ticketMovedRefusal(ctx, s, ds, id, cur, values, checked, edge)
			}
			return nil, nil
		}
	}
	return ds.Update(ctx, t, id, values, returningCols)
}

// registerTicketMoves validates ticket state moves on update and the
// starting state on create, for the anchor and every flattened ticket
// kind — the same tables registerTicketStateDefault covers. Schemas
// without WorkflowStates or WorkflowTransitions skip it entirely.
func registerTicketMoves(s ir.Schema, ds DataSource, h *Hooks, flatKinds map[string]string, roleHolders RoleHolderFunc) {
	if _, hasWS := s.Tables["WorkflowStates"]; !hasWS {
		return
	}
	if _, hasTr := s.Tables["WorkflowTransitions"]; !hasTr {
		return
	}
	anchor, hasAnchor := s.Tables[ir.TicketAnchorTable]
	if !hasAnchor {
		return
	}
	h.BeforeCreate(anchor.Name, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		return checkTicketCreate(ctx, s, ds, anchor, "ticket", input)
	})
	h.BeforeUpdate(anchor.Name, func(ctx context.Context, _ ir.TableDef, id any, input map[string]any) error {
		_, err := checkTicketUpdate(ctx, s, ds, roleHolders, anchor, "ticket", flatKinds, id, input)
		return err
	})
	for table, kind := range flatKinds {
		table, kind := table, kind
		def, ok := s.Tables[table]
		if !ok {
			continue
		}
		h.BeforeCreate(table, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
			return checkTicketCreate(ctx, s, ds, def, kind, input)
		})
		h.BeforeUpdate(table, func(ctx context.Context, _ ir.TableDef, id any, input map[string]any) error {
			_, err := checkTicketUpdate(ctx, s, ds, roleHolders, def, kind, flatKinds, id, input)
			return err
		})
	}
}

// ticketOwner resolves the workflow owner the way registerTicketStateDefault
// does: a template id when the ticket has one (input wins on update, the
// create path has no stored row), otherwise the kind discriminator.
func ticketOwner(def ir.TableDef, flatKind string, input, stored map[string]any) (templateID, kind string) {
	if _, ok := def.FieldsByName["template_id"]; ok {
		if v := canonicalTicketValue(input["template_id"]); v != "" {
			return v, ""
		}
		if v := canonicalTicketValue(stored["template_id"]); v != "" {
			return v, ""
		}
	}
	if v, ok := input["kind"].(string); ok && v != "" {
		return "", v
	}
	if v := canonicalTicketValue(stored["kind"]); v != "" {
		return "", v
	}
	if flatKind != "" {
		return "", flatKind
	}
	return "", "ticket"
}

// moveTableCols keeps the wanted columns the table actually carries.
// Workflow tables vary across schemas (a typed-kind-only vocabulary
// may omit template_id); the move hook reads what exists and treats a
// missing check as vacuous rather than failing the schema.
func moveTableCols(t ir.TableDef, want ...string) []string {
	var out []string
	for _, c := range want {
		if _, ok := t.FieldsByName[c]; ok {
			out = append(out, c)
		}
	}
	return out
}

// moveTargetState loads the target state row, failing closed when it
// cannot be resolved.
func moveTargetState(ctx context.Context, ds DataSource, s ir.Schema, targetID string) (map[string]any, error) {
	ws := s.Tables["WorkflowStates"]
	cols := moveTableCols(ws, "id", "ticket_kind", "template_id", "name", "turn", "state_type", "handler")
	row, err := ds.GetByID(ctx, ws, cols, targetID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("target state %q not found", targetID)
	}
	return row, nil
}

// stateLabel names a state row for denial messages: its name when known,
// its id otherwise.
func stateLabel(row map[string]any, fallback string) string {
	if row != nil {
		if n, _ := row["name"].(string); n != "" {
			return n
		}
		if id := canonicalTicketValue(row["id"]); id != "" {
			return id
		}
	}
	return fallback
}

// checkSameWorkflow applies rule 1: the target state must belong to the
// ticket's workflow. An owner column the table does not carry cannot
// distinguish workflows, so that side of the check is vacuous.
func checkSameWorkflow(target map[string]any, templateID, kind, targetID string) error {
	to := stateLabel(target, targetID)
	if templateID != "" {
		if tv, ok := target["template_id"]; ok {
			if got := canonicalTicketValue(tv); got != templateID {
				return &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 1: same workflow): target state %q is not in template %q", to, templateID)}
			}
		}
		return nil
	}
	if kv, ok := target["ticket_kind"]; ok {
		if got := canonicalTicketValue(kv); got != kind {
			return &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 1: same workflow): target state %q is not in kind %q", to, kind)}
		}
	}
	return nil
}

// moveEdges loads every WorkflowTransitions row from stored state to
// target, ordered by name then id so multi-edge denials are
// deterministic.
func moveEdges(ctx context.Context, ds DataSource, s ir.Schema, fromID, toID string) ([]map[string]any, error) {
	tr := s.Tables["WorkflowTransitions"]
	cols := moveTableCols(tr, "id", "name", "from_state_id", "to_state_id", "roles", "guard")
	rows, err := ds.List(ctx, tr, cols,
		ListOptions{Predicate: &Predicate{Op: OpAnd, Sub: []Predicate{
			{Op: OpEq, Column: "from_state_id", Value: fromID},
			{Op: OpEq, Column: "to_state_id", Value: toID},
		}}})
	if err != nil {
		return nil, err
	}
	sort.Slice(rows, func(i, j int) bool {
		ni, _ := rows[i]["name"].(string)
		nj, _ := rows[j]["name"].(string)
		if ni != nj {
			return ni < nj
		}
		return fmt.Sprint(rows[i]["id"]) < fmt.Sprint(rows[j]["id"])
	})
	return rows, nil
}

// edgeRoles reads one transition's roles list. A missing or null list
// admits everyone; a malformed one denies the edge (fail closed).
func edgeRoles(edge map[string]any) ([]string, error) {
	v, ok := edge["roles"]
	if !ok || v == nil {
		return nil, nil
	}
	return roleList(v)
}

// checkCallerAdmitted applies rules 3 and 4 across the candidate edges.
// It returns the name of the edge that admitted the caller and passed
// its guard. When no edge allows, the denial is the guard message of an
// edge that admitted the caller when there is one, otherwise it names
// the transition and the roles it needs. The guard result carries the
// admitting edge's guard denial for TicketLog data.guard_result.
//
// Invariant: a guard's ticket.* and data.* operands come from the def of
// the row's kind, whatever mutation carries the move (see guardSubject).
// The kind row is read lazily, only when an edge admits the caller.
func checkCallerAdmitted(ctx context.Context, ds DataSource, s ir.Schema, def ir.TableDef, flatKinds map[string]string, id any, stored, patch map[string]any, edges []map[string]any, roleHolders RoleHolderFunc) (name, guardResult string, err error) {
	u, hasUser := auth.UserFromContext(ctx)
	callerKind := ""
	userID := ""
	if hasUser {
		callerKind = u.Kind
		userID = u.ID
	}

	// Collect every named (non-kind:) role across the edges so the
	// holder query runs once.
	var held []string
	{
		seen := map[string]bool{}
		var names []string
		for _, e := range edges {
			roles, err := edgeRoles(e)
			if err != nil {
				continue
			}
			for _, r := range roles {
				if strings.HasPrefix(r, "kind:") || seen[r] {
					continue
				}
				seen[r] = true
				names = append(names, r)
			}
		}
		if len(names) > 0 {
			groupPath, err := moveGroupPath(ctx, ds, s, stored, patch)
			if err != nil {
				return "", "", &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 3: caller admitted): cannot resolve group for role check: %v", err)}
			}
			if roleHolders != nil {
				held, err = roleHolders(ctx, userID, names, groupPath)
				if err != nil {
					return "", "", &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 3: caller admitted): role check failed: %v", err)}
				}
			}
		}
	}

	var guardMessage, admitter string
	var gctx *workflow.Context
	for _, e := range edges {
		name, _ := e["name"].(string)
		if name == "" {
			name = fmt.Sprint(e["id"])
		}
		{
			roles, err := edgeRoles(e)
			if err != nil {
				continue
			}
			if !workflow.Admits(roles, callerKind, held) {
				continue
			}
			guard, _ := e["guard"].(string)
			if strings.TrimSpace(guard) == "" {
				// An empty guard allows; no context (and no kind-row
				// read) is needed.
				return name, "", nil
			}
			if gctx == nil {
				gdef, grow, err := guardSubject(ctx, ds, s, def, flatKinds, stored, patch, id)
				if err != nil {
					return "", "", &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 4: guard passes): cannot build guard context: %v", err)}
				}
				built, err := buildGuardContext(ctx, ds, s, gdef, grow, patch, u, hasUser, guardUnion(edges))
				if err != nil {
					return "", "", &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 4: guard passes): cannot build guard context: %v", err)}
				}
				gctx = &built
			}
			res := workflow.Eval(guard, *gctx)
			if !res.Allowed {
				if guardMessage == "" {
					guardMessage = res.Message
					if guardMessage == "" {
						guardMessage = "guard blocked the transition"
					}
					admitter = name
				}
				continue
			}
		}
		return name, "", nil
	}
	if guardMessage != "" {
		return admitter, guardMessage, &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 4: guard passes): %s", guardMessage)}
	}
	first := edges[0]
	firstName, _ := first["name"].(string)
	if firstName == "" {
		firstName = fmt.Sprint(first["id"])
	}
	roles, _ := edgeRoles(first)
	return firstName, "", &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 3: caller admitted): transition %q needs one of: %s", firstName, strings.Join(roles, ", "))}
}

// moveGroupPath resolves the ltree path of the ticket's group for the
// role-holder reach check, from the stored row overlaid with the patch.
func moveGroupPath(ctx context.Context, ds DataSource, s ir.Schema, stored, patch map[string]any) (string, error) {
	groupID := canonicalTicketValue(patch["group_id"])
	if groupID == "" {
		groupID = canonicalTicketValue(stored["group_id"])
	}
	if groupID == "" {
		return "", fmt.Errorf("ticket carries no group_id")
	}
	g, ok := s.Tables["Groups"]
	if !ok {
		return "", fmt.Errorf("schema has no Groups table")
	}
	row, err := ds.GetByID(ctx, g, moveTableCols(g, "path"), groupID)
	if err != nil {
		return "", err
	}
	if row == nil {
		return "", fmt.Errorf("group %q not found", groupID)
	}
	path, _ := row["path"].(string)
	if path == "" {
		return "", fmt.Errorf("group %q has no path", groupID)
	}
	return path, nil
}

// checkNoTrap applies rule 5: the target may not be a non-terminal
// computer state with no handler.
func checkNoTrap(target map[string]any, targetID string) error {
	turn, _ := target["turn"].(string)
	if !strings.EqualFold(turn, "computer") {
		return nil
	}
	stateType, _ := target["state_type"].(string)
	if strings.EqualFold(stateType, "done") || strings.EqualFold(stateType, "dropped") {
		return nil
	}
	if h, _ := target["handler"].(string); strings.TrimSpace(h) != "" {
		return nil
	}
	return &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 5: no trap): target state %q is a non-terminal computer state with no handler", stateLabel(target, targetID))}
}

// resolveAnchorTemplateID reads the template_id for a ticket moved
// through the Tickets anchor, which carries no template_id column
// itself. When the ticket's kind (from its stored anchor row) is a
// flattened kind whose def does carry template_id, the template is read
// through that flattened def and becomes the workflow owner. Typed
// kinds and bare anchor tickets keep today's resolution: "" with no
// read. A read failure is returned so the caller denies with a
// message, like the hook's other read failures.
func resolveAnchorTemplateID(ctx context.Context, ds DataSource, s ir.Schema, def ir.TableDef, flatKinds map[string]string, kind string, id any) (string, error) {
	if _, ok := def.FieldsByName["template_id"]; ok {
		return "", nil
	}
	if kind == "" {
		return "", nil
	}
	var flatTable string
	for table, value := range flatKinds {
		if strings.EqualFold(value, kind) {
			flatTable = table
			break
		}
	}
	if flatTable == "" {
		return "", nil
	}
	flatDef, ok := s.Tables[flatTable]
	if !ok {
		return "", nil
	}
	if _, ok := flatDef.FieldsByName["template_id"]; !ok {
		return "", nil
	}
	row, err := ds.GetByID(ctx, flatDef, moveTableCols(flatDef, "template_id"), id)
	if err != nil {
		return "", err
	}
	if row == nil {
		return "", nil
	}
	return canonicalTicketValue(row["template_id"]), nil
}

// decideTicketMove is the five move rules (plus the accessrequests
// rule) without any recording: it returns the admitting edge's name and
// the admitting edge's guard denial ("" when no guard denied), or the
// denial error, and files no TicketLog row. The write path wraps it
// with the denied-row filing; _access calls it directly. The patch must
// already carry the target state_id.
func decideTicketMove(ctx context.Context, s ir.Schema, ds DataSource, roleHolders RoleHolderFunc, def ir.TableDef, flatKind string, flatKinds map[string]string, id any, stored map[string]any, patch map[string]any) (string, string, error) {
	targetID := canonicalTicketValue(patch["state_id"])
	if targetID == "" {
		// Clearing the state is rejected by rejectStateClear; no move
		// is decided without a target.
		return "", "", nil
	}
	if stored == nil {
		return "", "", &moveDenied{msg: fmt.Sprintf("ticket move denied: ticket %v not found", id)}
	}
	if canonicalTicketValue(stored["state_id"]) == targetID {
		return "", "", nil // not a change
	}
	fromID := canonicalTicketValue(stored["state_id"])

	// The accessrequests rule comes first and outranks the five rules:
	// the kind is read from the stored row, so both mutations that can
	// carry a request (the typed updateAccessRequests and the generic
	// updateTickets) are covered, and no edge, role or guard is read —
	// the approval routes decide a request, not the workflow.
	if err := checkAccessRequestMove(stored); err != nil {
		return "", "", err
	}

	templateID, kind := ticketOwner(def, flatKind, patch, stored)
	if templateID == "" {
		resolved, err := resolveAnchorTemplateID(ctx, ds, s, def, flatKinds, kind, id)
		if err != nil {
			return "", "", &moveDenied{msg: fmt.Sprintf("ticket move denied: cannot resolve template for ticket %v: %v", id, err)}
		}
		if resolved != "" {
			templateID = resolved
		}
	}
	target, err := moveTargetState(ctx, ds, s, targetID)
	if err != nil {
		return "", "", &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 1: same workflow): %v", err)}
	}
	if err := checkSameWorkflow(target, templateID, kind, targetID); err != nil {
		return "", "", err
	}
	edges, err := moveEdges(ctx, ds, s, fromID, targetID)
	if err != nil {
		return "", "", &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 2: edge exists): cannot read transitions: %v", err)}
	}
	if len(edges) == 0 {
		var storedRow map[string]any
		if fromID != "" {
			storedRow, _ = ds.GetByID(ctx, s.Tables["WorkflowStates"], moveTableCols(s.Tables["WorkflowStates"], "id", "name"), fromID)
		}
		return "", "", &moveDenied{msg: fmt.Sprintf("ticket move denied (rule 2: edge exists): no transition runs from %q to %q",
			stateLabel(storedRow, fromID), stateLabel(target, targetID))}
	}
	name, guardResult, err := checkCallerAdmitted(ctx, ds, s, def, flatKinds, id, stored, patch, edges, roleHolders)
	if err != nil {
		return name, guardResult, err
	}
	if err := checkNoTrap(target, targetID); err != nil {
		return name, "", err
	}
	return name, "", nil
}

// checkTicketUpdate validates an update patch that changes state_id.
// It returns the name of the admitting transition on success. A patch
// that does not change the state, or a ticket table whose patch carries
// no state_id, passes untouched. Every denial files one TicketLog
// transition row (status denied) before it is returned.
//
// An accessrequests row is refused before any of the five rules apply
// (see checkAccessRequestMove).
func checkTicketUpdate(ctx context.Context, s ir.Schema, ds DataSource, roleHolders RoleHolderFunc, def ir.TableDef, flatKind string, flatKinds map[string]string, id any, patch map[string]any) (string, error) {
	var stored map[string]any
	targetID := canonicalTicketValue(patch["state_id"])
	deny := func(edge, from, to, guardResult string, err error) (string, error) {
		groupID := ticketGroupID(stored)
		if groupID == "" {
			groupID = ticketGroupID(patch)
		}
		recordTicketLogDenied(s, ds, id, groupID, ticketMoveOutcome{
			transition: edge, from: from, to: to, actorID: moveActorID(ctx), agent: moveAgentID(ctx),
			message: err.Error(), status: "denied", guardResult: guardResult})
		return "", err
	}
	raw, present := patch["state_id"]
	if !present {
		return "", nil
	}
	targetID = canonicalTicketValue(raw)
	if targetID == "" {
		// Clearing the state is rejected by rejectStateClear; this
		// hook has nothing to check without a target.
		return "", nil
	}
	var err error
	stored, err = ds.GetByID(ctx, def, AllColumns(def), id)
	if err != nil {
		return deny("", "", targetID, "", &moveDenied{msg: fmt.Sprintf("ticket move denied: cannot read ticket %v: %v", id, err)})
	}
	name, guardResult, err := decideTicketMove(ctx, s, ds, roleHolders, def, flatKind, flatKinds, id, stored, patch)
	if err != nil {
		var from string
		if stored != nil {
			from = canonicalTicketValue(stored["state_id"])
		}
		return deny(name, from, targetID, guardResult, err)
	}
	if canonicalTicketValue(stored["state_id"]) == targetID {
		return "", nil // not a change
	}
	fromID := canonicalTicketValue(stored["state_id"])
	// Hand the checked state to the write path the way planReparent
	// hands a subtree move: the resolver pops it and the anchor UPDATE
	// carries AND state_id = <checked id>. The transition name rides
	// alongside so the resolver can file the allowed row after the
	// write.
	patch[ticketCheckedStateKey] = fromID
	patch[ticketTransitionKey] = name
	return name, nil
}

// checkTicketCreate validates the starting state of a create (rules 1
// and 5 only): the stamped or caller-named state must belong to the
// ticket's workflow and must not strand the ticket in an unbound
// non-terminal computer state. Denials file one TicketLog transition
// row; filing a ticket is not a move, so an allowed create files none.
//
// An accessrequests request is filed in one state only — `requested`.
// The approval routes move a request, so a create that names `approved`
// or `denied` claims a decision nothing made; the refusal names the
// rule and the way out, like the update's.
func checkTicketCreate(ctx context.Context, s ir.Schema, ds DataSource, def ir.TableDef, flatKind string, input map[string]any) error {
	targetID := canonicalTicketValue(input["state_id"])
	if targetID == "" {
		return nil // the entry-state stamp owns the default, not this hook
	}
	deny := func(err error) error {
		recordTicketLogDenied(s, ds, input["id"], ticketGroupID(input), ticketMoveOutcome{
			to: targetID, actorID: moveActorID(ctx), agent: moveAgentID(ctx),
			message: err.Error(), status: "denied"})
		return err
	}
	if err := checkAccessRequestCreate(ctx, s, ds, def, flatKind, input, targetID); err != nil {
		return deny(err)
	}
	templateID, kind := ticketOwner(def, flatKind, input, nil)
	target, err := moveTargetState(ctx, ds, s, targetID)
	if err != nil {
		return deny(&moveDenied{msg: fmt.Sprintf("ticket move denied (rule 1: same workflow): %v", err)})
	}
	if err := checkSameWorkflow(target, templateID, kind, targetID); err != nil {
		return deny(err)
	}
	if err := checkNoTrap(target, targetID); err != nil {
		return deny(err)
	}
	return nil
}

// guardUnion concatenates the candidate edges' guard texts so the guard
// context can tell which optional operands (links.*, actor.email) any
// of them names.
func guardUnion(edges []map[string]any) string {
	var sb strings.Builder
	for _, e := range edges {
		if g, _ := e["guard"].(string); g != "" {
			sb.WriteString(g)
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

// guardSubject resolves the def and row a guard reads. Invariant: the
// guard's ticket.* and data.* operands come from the def of the ticket's
// own kind, whichever mutation carries the move. The kind is the
// patched kind when the patch carries one (as ticketOwner), otherwise
// the stored kind. When it names a flattened kind other than def, the
// kind's merged anchor-and-extension row is read and overlaid onto the
// anchor row, so id, state_id and kind stay present; the kind row's
// data wins when its def has one, else the anchor's data stays. Empty
// or unknown kinds, the def's own table (update<Kind>), a missing table
// and an anchor row with no extension row return def, stored with no
// read. A read error is returned; the caller denies.
func guardSubject(ctx context.Context, ds DataSource, s ir.Schema, def ir.TableDef, flatKinds map[string]string, stored, patch map[string]any, id any) (ir.TableDef, map[string]any, error) {
	kind := ""
	if v, ok := patch["kind"].(string); ok && v != "" {
		kind = v
	} else {
		kind = canonicalTicketValue(stored["kind"])
	}
	if kind == "" {
		return def, stored, nil
	}
	var flatTable string
	for table, value := range flatKinds {
		if strings.EqualFold(value, kind) {
			flatTable = table
			break
		}
	}
	if flatTable == "" || flatTable == def.Name {
		return def, stored, nil
	}
	kindDef, ok := s.Tables[flatTable]
	if !ok {
		return def, stored, nil
	}
	row, err := ds.GetByID(ctx, kindDef, AllColumns(kindDef), id)
	if err != nil {
		return def, stored, err
	}
	if row == nil {
		return def, stored, nil
	}
	merged := make(map[string]any, len(stored)+len(row))
	for k, v := range stored {
		merged[k] = v
	}
	for k, v := range row {
		merged[k] = v
	}
	return kindDef, merged, nil
}

// accessRequestMoveMessage is the one refusal for changing the state of
// an access request: it names the rule and the way out.
func accessRequestMoveMessage() string {
	return "accessrequests: a request is approved or denied from its approval screen " +
		"(POST /accessrequests/approve or /accessrequests/deny); changing its state does not grant anything"
}

// checkAccessRequestMove refuses a state change on an accessrequests row
// when it arrives as an ordinary update. The five move rules never apply
// to this kind: an approval writes a membership, a grant or a role and
// only then moves the row, so a mutation that moves the state alone would
// leave a ticket reading approved with nothing granted. The refusal
// covers both mutations that can carry a request — the typed
// updateAccessRequests, whose def is the kind's flattened def, and the
// generic updateTickets, whose def is the anchor — because the kind is
// taken from the stored row, never from the input: an anchor update of a
// request may leave the kind column out of its patch, and a caller may
// patch the kind itself. The stored row is the only truth about what the
// ticket is.
//
// An update that names the stored state is not a change and passes, as
// do updates of other fields: the caller has already established that
// the patch changes state_id before it runs this.
func checkAccessRequestMove(stored map[string]any) error {
	// The anchor `kind` discriminator is on both rows the hook reads: the
	// anchor's own column, and the flattened kind's def, which is the
	// anchor's fields plus the kind's typed ones (ExpandTicketKinds).
	if !strings.EqualFold(canonicalTicketValue(stored["kind"]), AccessRequestsKind) {
		return nil
	}
	return &moveDenied{msg: accessRequestMoveMessage()}
}

// checkAccessRequestCreate refuses a starting state other than the
// workflow's entry for a request. A request is decided, never filed
// decided: the approval routes are the only way out of requested, so a
// create that names approved or denied claims a decision nothing made.
// The kind is the discriminator the row carries — the flatKind the hook
// was registered for on the typed path, or the kind the input names on
// the anchor path. A create that names no state passes untouched: the
// entry-state stamp owns that default, and the converged accessrequests
// workflow marks requested as its entry.
//
// An entry that cannot be resolved is not this rule's business: the
// workflow rules below deny a starting state the kind's workflow does
// not carry, and an unresolvable entry would double the message.
func checkAccessRequestCreate(ctx context.Context, s ir.Schema, ds DataSource, def ir.TableDef, flatKind string, input map[string]any, targetID string) error {
	kind := flatKind
	if v := canonicalTicketValue(input["kind"]); v != "" {
		kind = v
	}
	if !strings.EqualFold(kind, AccessRequestsKind) {
		return nil
	}
	if _, ok := input["template_id"]; ok {
		return nil // a template workflow is not the kind's converged one
	}
	if _, ok := def.FieldsByName["state_id"]; !ok {
		return nil
	}
	ws, ok := s.Tables["WorkflowStates"]
	if !ok {
		return nil
	}
	entry, err := lookupEntryStateID(ctx, ds, s, ws, "kind "+AccessRequestsKind,
		Predicate{Op: OpEq, Column: "ticket_kind", Value: AccessRequestsKind})
	if err != nil || entry == "" || entry == targetID {
		return nil
	}
	return &moveDenied{msg: fmt.Sprintf("accessrequests: a request is filed in %q, never in %q — a decision comes from its approval screen "+
		"(POST /accessrequests/approve or /accessrequests/deny), which is the only way out of %q",
		AccessRequestsRequested, targetID, AccessRequestsRequested)}
}

// buildGuardContext assembles the workflow.Context for one move: the
// stored row overlaid with the patch keyed by GraphQL field name, the
// row's data object, the actor, the current time, and empty history.
// Links (including links.blocked_by_open) load only when a guard names
// a links. operand; the actor email is looked up only when a guard
// names actor.email. Any read failure is returned — the caller denies.
// Invariant: def and stored are the ticket's own kind's (guardSubject),
// so ticket.* and data.* read the kind's columns whichever mutation
// carries the move; patch keys the def lacks are ignored in ticket.*.
func buildGuardContext(ctx context.Context, ds DataSource, s ir.Schema, def ir.TableDef, stored, patch map[string]any, u auth.User, haveUser bool, guards string) (workflow.Context, error) {
	overlaid := make(map[string]any, len(stored)+len(patch))
	for k, v := range stored {
		overlaid[k] = v
	}
	for k, v := range patch {
		overlaid[k] = v
	}
	ticket := make(map[string]any, len(def.Fields))
	for i := range def.Fields {
		ticket[fieldGQLName(def.Fields[i].Name)] = overlaid[def.Fields[i].Name]
	}
	var data map[string]any
	if m, ok := overlaid["data"].(map[string]any); ok && m != nil {
		data = m
	}
	if data == nil {
		data = map[string]any{}
	}
	gctx := workflow.Context{
		Ticket:  ticket,
		Data:    data,
		History: []string{},
		Now:     time.Now(),
	}
	if haveUser {
		gctx.Actor.Kind = u.Kind
		gctx.Actor.ID = u.ID
		gctx.Actor.Agent = u.Agent()
		if strings.Contains(guards, "actor.email") {
			users, ok := s.Tables["Users"]
			if !ok {
				return workflow.Context{}, fmt.Errorf("schema has no Users table")
			}
			row, err := ds.GetByID(ctx, users, []string{"email"}, u.ID)
			if err != nil {
				return workflow.Context{}, err
			}
			if row == nil {
				return workflow.Context{}, fmt.Errorf("user %q not found", u.ID)
			}
			if email, _ := row["email"].(string); email != "" {
				gctx.Actor.Email = email
			}
		}
	}
	if strings.Contains(guards, "links.") {
		counts, err := moveLinkCounts(ctx, ds, s, canonicalTicketValue(stored["id"]))
		if err != nil {
			return workflow.Context{}, err
		}
		gctx.Links = counts
	}
	return gctx, nil
}

// moveLinkCounts folds the TicketLinks rows involving the ticket into
// the guard-context Links map (workflow.LinkCounts) and adds
// blocked_by_open: the number of inward blocks edges whose source
// ticket is in a state whose category is neither done nor dropped. A
// source whose state cannot be resolved counts as open.
func moveLinkCounts(ctx context.Context, ds DataSource, s ir.Schema, ticketID string) (map[string]int, error) {
	tl, ok := s.Tables["TicketLinks"]
	if !ok {
		return nil, fmt.Errorf("schema has no TicketLinks table")
	}
	cols := []string{"from_ticket_id", "to_ticket_id", "kind"}
	outRows, err := ds.ListByForeignKey(ctx, tl, cols, "from_ticket_id", ticketID)
	if err != nil {
		return nil, err
	}
	inRows, err := ds.ListByForeignKey(ctx, tl, cols, "to_ticket_id", ticketID)
	if err != nil {
		return nil, err
	}
	edges := make([]workflow.Edge, 0, len(outRows)+len(inRows))
	for _, r := range append(outRows, inRows...) {
		edges = append(edges, workflow.Edge{
			FromTicketID: fmt.Sprint(r["from_ticket_id"]),
			ToTicketID:   fmt.Sprint(r["to_ticket_id"]),
			Kind:         fmt.Sprint(r["kind"]),
		})
	}
	counts := workflow.LinkCounts(ticketID, edges)
	open := 0
	for _, e := range edges {
		if e.Kind != "blocks" || e.ToTicketID != ticketID {
			continue
		}
		if !linkSourceOpen(ctx, ds, s, e.FromTicketID) {
			continue
		}
		open++
	}
	counts["blocked_by_open"] = open
	return counts, nil
}

// linkSourceOpen reports whether the link source ticket counts as open:
// its state's category is neither done nor dropped, or its state
// cannot be resolved at all.
func linkSourceOpen(ctx context.Context, ds DataSource, s ir.Schema, sourceID string) bool {
	anchor, ok := s.Tables[ir.TicketAnchorTable]
	if !ok {
		return true
	}
	src, err := ds.GetByID(ctx, anchor, moveTableCols(anchor, "state_id"), sourceID)
	if err != nil || src == nil {
		return true
	}
	stateID := canonicalTicketValue(src["state_id"])
	if stateID == "" {
		return true
	}
	ws, ok := s.Tables["WorkflowStates"]
	if !ok {
		return true
	}
	st, err := ds.GetByID(ctx, ws, moveTableCols(ws, "category"), stateID)
	if err != nil || st == nil {
		return true
	}
	cat, _ := st["category"].(string)
	return !strings.EqualFold(cat, "done") && !strings.EqualFold(cat, "dropped")
}
