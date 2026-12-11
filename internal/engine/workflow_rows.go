package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"

	"example.com/omni/gen/ir"
	"example.com/omni/workflow"
)

// registerWorkflowRowGuards validates WorkflowStates, WorkflowTransitions
// and TicketTemplates writes. The server owns what a workflow means, so it
// refuses rows that could never work: a transition across two workflows, a
// guard that does not parse, a malformed role list, outcome routes naming
// states of another workflow, a template entry state that belongs to
// another template. Style mirrors registerTicketLinkGuard: a partial update
// is filled in from the stored row before the check.
//
// **invariant:** this hook checks rows only, never ticket state changes.
// It does not check that a named role exists (roles are created per group,
// often after the workflow is seeded) and does not require a handler on a
// computer state (plugins create the state first and bind it in a second
// write).
func registerWorkflowRowGuards(s ir.Schema, ds DataSource, h *Hooks) {
	ws, hasWS := s.Tables["WorkflowStates"]
	if !hasWS {
		return
	}
	if tr, ok := s.Tables["WorkflowTransitions"]; ok {
		registerWorkflowTransitionGuard(tr, ws, ds, h)
	}
	registerWorkflowStateGuard(ws, ds, h)
	registerKindInitialGuard(ws, ds, h)
	if tt, ok := s.Tables["TicketTemplates"]; ok {
		registerTemplateEntryGuard(tt, ws, ds, h)
	}
}

// workflowOf names the workflow a state row belongs to: its typed kind or
// its template. Empty means the row is in neither.
func workflowOf(row map[string]any) string {
	if k := rowString(row["ticket_kind"]); k != "" {
		return "kind " + k
	}
	if t := rowString(row["template_id"]); t != "" {
		return "template " + t
	}
	return ""
}

func rowString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case [16]byte, uuid.UUID:
		// PgxSource normalizes uuid columns to canonical strings, so
		// this branch only sees values that did not come through
		// PgxSource (NOTIFY payloads, direct rows.Values, test inputs).
		return groupIDString(x)
	}
	return fmt.Sprint(v)
}

// jsonValue decodes a jsonb value that may arrive already decoded or as
// JSON text/bytes.
func jsonValue(v any) (any, error) {
	switch x := v.(type) {
	case string:
		var out any
		if err := json.Unmarshal([]byte(x), &out); err != nil {
			return nil, err
		}
		return out, nil
	case []byte:
		var out any
		if err := json.Unmarshal(x, &out); err != nil {
			return nil, err
		}
		return out, nil
	}
	return v, nil
}

// roleList reads a roles value as a list of strings.
func roleList(v any) ([]string, error) {
	v, err := jsonValue(v)
	if err != nil {
		return nil, fmt.Errorf("not valid JSON: %v", err)
	}
	switch x := v.(type) {
	case []string:
		return x, nil
	case []any:
		out := make([]string, len(x))
		for i, e := range x {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("roles[%d] is %T, want a string", i, e)
			}
			out[i] = s
		}
		return out, nil
	}
	return nil, fmt.Errorf("must be a JSON list of role names, got %T", v)
}

func registerWorkflowTransitionGuard(tr, ws ir.TableDef, ds DataSource, h *Hooks) {
	tableName := tr.Name
	checkEndpoints := func(ctx context.Context, input map[string]any) error {
		from, to := rowString(input["from_state_id"]), rowString(input["to_state_id"])
		if from == "" || to == "" {
			return fmt.Errorf("%s: from_state_id and to_state_id are required", tableName)
		}
		var keys [2]string
		for i, id := range []string{from, to} {
			row, err := ds.GetByID(ctx, ws, []string{"id", "ticket_kind", "template_id"}, id)
			if err != nil {
				return err
			}
			if row == nil {
				return fmt.Errorf("%s: endpoints must exist: state %s not found", tableName, id)
			}
			keys[i] = workflowOf(row)
		}
		if keys[0] == "" || keys[0] != keys[1] {
			return fmt.Errorf("%s: endpoints must be in the same workflow: from_state_id %s is in %q, to_state_id %s is in %q", tableName, from, keys[0], to, keys[1])
		}
		return nil
	}
	checkGuard := func(input map[string]any) error {
		g, ok := input["guard"].(string)
		if !ok || strings.TrimSpace(g) == "" {
			return nil
		}
		canon, err := workflow.ParseGuard(g)
		if err != nil {
			return fmt.Errorf("%s: guard does not parse: %v", tableName, err)
		}
		input["guard"] = canon
		return nil
	}
	carriedRoles := func(input map[string]any) (bool, error) {
		v, ok := input["roles"]
		if !ok || v == nil {
			return false, nil
		}
		roles, err := roleList(v)
		if err != nil {
			return true, fmt.Errorf("%s: roles invalid: %v", tableName, err)
		}
		if err := workflow.ValidateRoles(roles); err != nil {
			return true, fmt.Errorf("%s: roles invalid: %v", tableName, err)
		}
		return true, nil
	}
	h.BeforeCreate(tableName, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		if err := checkEndpoints(ctx, input); err != nil {
			return err
		}
		if err := checkGuard(input); err != nil {
			return err
		}
		if _, err := carriedRoles(input); err != nil {
			return err
		}
		if _, ok := input["roles"]; !ok || input["roles"] == nil {
			// A create without roles stores the empty list: anyone
			// holding transition on the kind may cross the edge.
			input["roles"] = []string{}
		}
		return nil
	})
	h.BeforeUpdate(tableName, func(ctx context.Context, def ir.TableDef, id any, input map[string]any) error {
		_, hasFrom := input["from_state_id"]
		_, hasTo := input["to_state_id"]
		_, hasGuard := input["guard"]
		_, hasRoles := input["roles"]
		if !hasFrom && !hasTo && !hasGuard && !hasRoles {
			return nil
		}
		if hasFrom != hasTo {
			row, err := ds.GetByID(ctx, def, []string{"from_state_id", "to_state_id"}, id)
			if err != nil {
				return err
			}
			if row == nil {
				return fmt.Errorf("%s: row %v not found", tableName, id)
			}
			merged := map[string]any{"from_state_id": input["from_state_id"], "to_state_id": input["to_state_id"]}
			if !hasFrom {
				merged["from_state_id"] = row["from_state_id"]
			}
			if !hasTo {
				merged["to_state_id"] = row["to_state_id"]
			}
			if err := checkEndpoints(ctx, merged); err != nil {
				return err
			}
		} else if hasFrom && hasTo {
			if err := checkEndpoints(ctx, input); err != nil {
				return err
			}
		}
		if err := checkGuard(input); err != nil {
			return err
		}
		_, err := carriedRoles(input)
		return err
	})
}

func registerWorkflowStateGuard(ws ir.TableDef, ds DataSource, h *Hooks) {
	tableName := ws.Name
	check := func(ctx context.Context, self map[string]any, routes any) error {
		v, err := jsonValue(routes)
		if err != nil {
			return fmt.Errorf("%s: outcome_routes is not valid JSON: %v", tableName, err)
		}
		var m map[string]any
		switch x := v.(type) {
		case map[string]any:
			m = x
		case map[string]string:
			m = make(map[string]any, len(x))
			for k, e := range x {
				m[k] = e
			}
		default:
			return fmt.Errorf("%s: outcome_routes must be an object of outcome to state, got %T", tableName, v)
		}
		if len(m) == 0 {
			return nil
		}
		owner := workflowOf(self)
		if owner == "" {
			return fmt.Errorf("%s: outcome_routes need a workflow: ticket_kind or template_id is required", tableName)
		}
		col, val := "ticket_kind", rowString(self["ticket_kind"])
		if val == "" {
			col, val = "template_id", rowString(self["template_id"])
		}
		peers, err := ds.List(ctx, ws, []string{"id", "name"}, ListOptions{Predicate: &Predicate{Op: OpEq, Column: col, Value: val}})
		if err != nil {
			return err
		}
		known := map[string]bool{}
		for _, p := range peers {
			known[rowString(p["id"])] = true
			known[rowString(p["name"])] = true
		}
		// The state itself counts: a self-loop outcome is allowed.
		known[rowString(self["id"])] = true
		known[rowString(self["name"])] = true
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.TrimSpace(k) == "" {
				return fmt.Errorf("%s: outcome_routes keys must be non-empty", tableName)
			}
			to, ok := m[k].(string)
			if !ok || to == "" || !known[to] {
				return fmt.Errorf("%s: outcome_routes[%q] = %v must be the id or name of a state in the same workflow (%s)", tableName, k, m[k], owner)
			}
		}
		return nil
	}
	h.BeforeCreate(tableName, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		if r, ok := input["outcome_routes"]; ok && r != nil {
			return check(ctx, input, r)
		}
		return nil
	})
	h.BeforeUpdate(tableName, func(ctx context.Context, def ir.TableDef, id any, input map[string]any) error {
		r, ok := input["outcome_routes"]
		if !ok || r == nil {
			return nil
		}
		row, err := ds.GetByID(ctx, def, []string{"id", "ticket_kind", "template_id", "name"}, id)
		if err != nil {
			return err
		}
		if row == nil {
			return fmt.Errorf("%s: row %v not found", tableName, id)
		}
		self := map[string]any{"id": row["id"], "ticket_kind": row["ticket_kind"], "template_id": row["template_id"], "name": row["name"]}
		for _, k := range []string{"ticket_kind", "template_id", "name"} {
			if v, present := input[k]; present {
				self[k] = v
			}
		}
		return check(ctx, self, r)
	})
}

// registerKindInitialGuard keeps a typed kind's default unique: at most
// one WorkflowStates row per ticket_kind carries is_initial. A
// template-owned row may never carry it — a template's default lives in
// TicketTemplates.initial_state_id. Clearing the mark (false or null)
// is always allowed, so a converge that moves the default clears the
// old row first, then marks the new one. Schemas without the column
// (tests, older databases) register nothing.
func registerKindInitialGuard(ws ir.TableDef, ds DataSource, h *Hooks) {
	if !hasIsInitialColumn(ws) {
		return
	}
	tableName := ws.Name
	markedPeers := func(ctx context.Context, kind, selfID string) ([]string, error) {
		rows, err := ds.List(ctx, ws, []string{"id", "name", "is_initial"}, ListOptions{Predicate: &Predicate{Op: OpEq, Column: "ticket_kind", Value: kind}})
		if err != nil {
			return nil, err
		}
		var out []string
		for _, r := range rows {
			if fmt.Sprint(r["id"]) == selfID {
				continue
			}
			if isInitialTrue(r["is_initial"]) {
				out = append(out, rowString(r["name"]))
			}
		}
		sort.Strings(out)
		return out, nil
	}
	check := func(ctx context.Context, self map[string]any) error {
		if !isInitialTrue(self["is_initial"]) {
			return nil // clearing the mark is always allowed
		}
		if t := rowString(self["template_id"]); t != "" {
			return fmt.Errorf("%s: template-owned states cannot carry is_initial — a template's default lives in TicketTemplates.initial_state_id", tableName)
		}
		kind := rowString(self["ticket_kind"])
		if kind == "" {
			return nil // no workflow owner; the table's check constraint owns this row
		}
		peers, err := markedPeers(ctx, kind, rowString(self["id"]))
		if err != nil {
			return err
		}
		if len(peers) > 0 {
			return fmt.Errorf("%s: kind %s already marks %q as its default state (is_initial) — clear it before marking another", tableName, kind, peers[0])
		}
		return nil
	}
	h.BeforeCreate(tableName, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		return check(ctx, input)
	})
	h.BeforeUpdate(tableName, func(ctx context.Context, def ir.TableDef, id any, input map[string]any) error {
		v, present := input["is_initial"]
		if !present || v == nil || !isInitialTrue(v) {
			return nil // not marking: nothing to keep unique
		}
		row, err := ds.GetByID(ctx, def, []string{"id", "ticket_kind", "template_id"}, id)
		if err != nil {
			return err
		}
		if row == nil {
			return fmt.Errorf("%s: row %v not found", tableName, id)
		}
		self := map[string]any{"id": row["id"], "ticket_kind": row["ticket_kind"], "template_id": row["template_id"], "is_initial": v}
		for _, k := range []string{"ticket_kind", "template_id"} {
			if ov, ok := input[k]; ok {
				self[k] = ov
			}
		}
		return check(ctx, self)
	})
}

func registerTemplateEntryGuard(tt, ws ir.TableDef, ds DataSource, h *Hooks) {
	tableName := tt.Name
	check := func(ctx context.Context, templateID, stateID string) error {
		row, err := ds.GetByID(ctx, ws, []string{"id", "template_id"}, stateID)
		if err != nil {
			return err
		}
		if row == nil {
			return fmt.Errorf("%s: initial_state_id %s must be a state of this template: no such state", tableName, stateID)
		}
		if templateID == "" || rowString(row["template_id"]) != templateID {
			return fmt.Errorf("%s: initial_state_id %s must be a state of this template: it belongs to template %q", tableName, stateID, rowString(row["template_id"]))
		}
		return nil
	}
	h.BeforeCreate(tableName, func(ctx context.Context, _ ir.TableDef, input map[string]any) error {
		sid := rowString(input["initial_state_id"])
		if sid == "" {
			return nil
		}
		return check(ctx, rowString(input["id"]), sid)
	})
	h.BeforeUpdate(tableName, func(ctx context.Context, _ ir.TableDef, id any, input map[string]any) error {
		sid := rowString(input["initial_state_id"])
		if sid == "" {
			return nil
		}
		return check(ctx, rowString(id), sid)
	})
}
