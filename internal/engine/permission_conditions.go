package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// conditionRowsFor builds the rows a conditional rule is judged against
// for one write, reading the stored row only when a resolved rule for
// (action, table, targetPath) carries a condition. kind is "create",
// "update" or "delete". The returned rows are nil when no conditional
// rule resolved — the caller then authorizes without a row read.
func conditionRowsFor(ctx context.Context, eng *permissions.Engine, ds DataSource, t ir.TableDef, action, kind string, id any, values map[string]any) ([]map[string]any, error) {
	return conditionRowsForPath(ctx, eng, ds, t, action, kind, "", id, values)
}

// conditionRowsForPath is conditionRowsFor at an explicit target path.
func conditionRowsForPath(ctx context.Context, eng *permissions.Engine, ds DataSource, t ir.TableDef, action, kind, targetPath string, id any, values map[string]any) ([]map[string]any, error) {
	if ds == nil {
		return nil, nil
	}
	u, _ := auth.UserFromContext(ctx)
	req := permissions.Request{
		UserID:       u.ID,
		ResourceType: strings.ToLower(t.Name),
		Action:       action,
		TargetPath:   targetPath,
		ActorKind:    u.Kind,
	}
	need, err := eng.HasConditionalRules(ctx, req)
	if err != nil {
		return nil, err
	}
	if !need {
		return nil, nil
	}
	switch kind {
	case "create":
		return []map[string]any{values}, nil
	case "delete":
		if id == nil {
			return nil, nil
		}
		row, err := ds.GetByID(ctx, t, AllColumns(t), id)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, nil
		}
		return []map[string]any{row}, nil
	default: // update
		if id == nil {
			return []map[string]any{values}, nil
		}
		row, err := ds.GetByID(ctx, t, AllColumns(t), id)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return []map[string]any{values}, nil
		}
		patched := make(map[string]any, len(row)+len(values))
		for k, v := range row {
			patched[k] = v
		}
		for k, v := range values {
			patched[k] = v
		}
		return []map[string]any{row, patched}, nil
	}
}

// authorizeAtWithRows is authorizeAt with row states for conditional rules.
func authorizeAtWithRows(ctx context.Context, eng *permissions.Engine, rec *auditRecorder, action, table, targetPath string, rows []map[string]any) error {
	u, ok := auth.UserFromContext(ctx)
	userID := ""
	actorKind := ""
	if ok {
		userID = u.ID
		actorKind = u.Kind
	}
	allowed, err := eng.Authorize(ctx, permissions.Request{
		UserID:       userID,
		ResourceType: strings.ToLower(table),
		Action:       action,
		TargetPath:   targetPath,
		ActorKind:    actorKind,
		Rows:         rows,
	})
	bound := ""
	if u, ok := auth.UserFromContext(ctx); ok {
		bound = u.GroupBound
	}
	if err != nil {
		return fmt.Errorf("permission check on %s.%s: %w", strings.ToLower(table), action, err)
	}
	if !allowed {
		if pluginID, isPlugin := pluginCallerID(ctx); isPlugin && pluginRecordMode {
			rec.recordObserved(ctx, pluginID, strings.ToLower(table), action)
			return nil
		}
		reason := fmt.Sprintf("not authorized to %s %s", action, table)
		if targetPath != "" {
			reason += " in " + targetPath
		}
		if br, ok := eng.BoundDenialReason(strings.ToLower(table), action, targetPath, bound); ok {
			reason += ": " + br
		}
		rec.recordDenial(ctx, "deny", strings.ToLower(table), reason)
		return fmt.Errorf("%s", reason)
	}
	return nil
}

// ResourceColumns returns the set of stored column names for a resource
// name (lower-cased table or ticket kind). For a ticket kind the
// columns are the anchor's plus the kind's extension columns — the
// flattened def's Fields, which is what a kind view reads and writes.
func ResourceColumns(s ir.Schema, resource string) (map[string]bool, bool) {
	for _, t := range s.Tables {
		if strings.ToLower(t.Name) == resource {
			cols := map[string]bool{}
			for _, f := range t.Fields {
				cols[f.Name] = true
			}
			return cols, true
		}
	}
	return nil, false
}

// validateRolePermissionCondition checks a RolePermissions write carrying
// a condition, against the schema. An update changing only action or
// resource re-validates the stored condition (fetched via ds).
func validateRolePermissionCondition(ctx context.Context, ds DataSource, s ir.Schema, id any, input map[string]any) error {
	raw, hasCond := input["conditions"]
	if !hasCond {
		if ds == nil || id == nil {
			return nil
		}
		// An update that changes only action or resource: re-validate the
		// stored condition against the new pair.
		if _, hasAction := input["action"]; !hasAction {
			if _, hasResource := input["resource"]; !hasResource {
				return nil
			}
		}
		rp, ok := s.Tables["RolePermissions"]
		if !ok {
			return nil
		}
		row, err := ds.GetByID(ctx, rp, AllColumns(rp), id)
		if err != nil || row == nil {
			return nil
		}
		stored, _ := row["conditions"]
		if stored == nil {
			return nil
		}
		raw = stored
	}
	condRaw, err := conditionRaw(raw)
	if err != nil || condRaw == nil {
		return nil
	}
	action, _ := input["action"].(string)
	resource, _ := input["resource"].(string)
	// Fall back to the stored pair on update, so changing only action or
	// only resource re-validates the stored condition against the new pair.
	if ds != nil && id != nil && (action == "" || resource == "") {
		if rp, ok := s.Tables["RolePermissions"]; ok {
			if row, err := ds.GetByID(ctx, rp, AllColumns(rp), id); err == nil && row != nil {
				if action == "" {
					action, _ = row["action"].(string)
				}
				if resource == "" {
					resource, _ = row["resource"].(string)
				}
			}
		}
	}
	if resource == "" {
		return nil
	}
	if err := validateConditionFor(action, resource, condRaw, s); err != nil {
		return err
	}
	return nil
}

func validateConditionFor(action, resource string, condRaw json.RawMessage, s ir.Schema) error {
	if !permissions.ConditionAllowedActions[action] {
		return fmt.Errorf("rolepermissions: condition on %s %s is not allowed — conditions require write, delete, transition, assign or change_owner", resource, action)
	}
	cols, ok := ResourceColumns(s, strings.ToLower(resource))
	if !ok {
		return fmt.Errorf("rolepermissions: condition on %s %s is not allowed — %s is not a table or ticket kind", resource, action, resource)
	}
	if err := permissions.ValidateCondition(condRaw, action, cols); err != nil {
		return fmt.Errorf("rolepermissions: condition on %s %s is invalid: %v", resource, action, err)
	}
	return nil
}

// conditionRaw normalizes a conditions input value to json.RawMessage.
// nil, "null", and empty values mean unconditional.
func conditionRaw(v any) (json.RawMessage, error) {
	switch t := v.(type) {
	case nil:
		return nil, nil
	case json.RawMessage:
		if string(t) == "null" {
			return nil, nil
		}
		return t, nil
	case []byte:
		if string(t) == "null" {
			return nil, nil
		}
		return json.RawMessage(t), nil
	case string:
		if t == "" || t == "null" {
			return nil, nil
		}
		return json.RawMessage(t), nil
	case map[string]any:
		b, err := json.Marshal(t)
		return b, err
	case []any:
		b, err := json.Marshal(t)
		return b, err
	default:
		b, err := json.Marshal(t)
		return b, err
	}
}
