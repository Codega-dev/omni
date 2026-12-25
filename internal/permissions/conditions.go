package permissions

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ricochet2200/glimmer/predicate"
)

// ConditionAllowedActions are the actions a non-null condition may
// accompany. Conditions are judged against a row, so only actions that
// operate on a row may carry one.
var ConditionAllowedActions = map[string]bool{
	ActionWrite:       true,
	ActionDelete:      true,
	ActionTransition:  true,
	ActionAssign:      true,
	ActionChangeOwner: true,
}

// validConditionRef reports whether ref is in the condition vocabulary:
// actor.id, actor.kind, or row.<column>. When columns is non-nil, the
// column must be a member; when nil, any non-empty column name is
// accepted (the shape check only).
func validConditionRef(ref string, columns map[string]bool) bool {
	switch ref {
	case "actor.id", "actor.kind":
		return true
	}
	if strings.HasPrefix(ref, "row.") && len(ref) > len("row.") {
		if columns == nil {
			return true
		}
		return columns[strings.TrimPrefix(ref, "row.")]
	}
	return false
}

// ParseCondition parses a stored condition — the JSON object a
// predicate.Node marshals to — and validates every ref against the
// vocabulary, with row.<column> restricted to columns when non-nil.
func ParseCondition(raw json.RawMessage, columns map[string]bool) (predicate.Node, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return predicate.Node{}, fmt.Errorf("permissions: condition is null")
	}
	text := predicate.Version + ":" + string(raw)
	node, err := predicate.Parse(text, func(r string) bool { return validConditionRef(r, columns) })
	if err != nil {
		return predicate.Node{}, fmt.Errorf("permissions: invalid condition: %w", err)
	}
	return node, nil
}

// ValidateCondition reports whether raw may be stored as a condition on
// a rule with the given action and resource columns. A null or empty
// condition is unconditional and always valid.
func ValidateCondition(raw json.RawMessage, action string, columns map[string]bool) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if !ConditionAllowedActions[action] {
		return fmt.Errorf("permissions: conditions are only allowed on write, delete, transition, assign and change_owner, not %q", action)
	}
	_, err := ParseCondition(raw, columns)
	return err
}

// EvalCondition evaluates a stored condition against one row and the
// caller. A condition that does not decode, or names a ref outside the
// vocabulary, is an error — the caller fails closed.
func EvalCondition(raw json.RawMessage, row map[string]any, actorID, actorKind string) (bool, error) {
	node, err := ParseCondition(raw, nil)
	if err != nil {
		return false, err
	}
	ok, _ := predicate.Evaluate(node, func(ref string) any {
		switch {
		case ref == "actor.id":
			return actorID
		case ref == "actor.kind":
			return actorKind
		case strings.HasPrefix(ref, "row."):
			if row == nil {
				return nil
			}
			return row[strings.TrimPrefix(ref, "row.")]
		}
		return nil
	})
	return ok, nil
}
