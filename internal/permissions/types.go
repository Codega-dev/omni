package permissions

import (
	"context"
	"encoding/json"
)

// Effect is a permission rule's verdict.
type Effect string

const (
	EffectAllow Effect = "allow"
	EffectDeny  Effect = "deny"
)

// Permission actions. read/write/delete/subscribe gate table access;
// invoke gates handler invocation on handler:<name> resources. The
// ticket actions transition, assign and change_owner gate the matching
// anchor-column change on a ticket update (state_id, assignee_id and
// owner_user_id respectively), authorizing on the kind's resource — the
// kind's lower-cased name, the same resource a write on that ticket
// uses (see the comment near the top of internal/engine/tickets.go).
// The pseudo-resource "schema" gates schema-fragment writes: a rule
// allowing write on "schema" with a target path of a group's ltree
// path authorises plan/apply to that group's fragment (group:<id>)
// and its descendants. Resolution with a target path already does the
// work — a grant in a group reaches its subtree — so no engine change
// was needed. Like handler:<name>, "schema" is a non-table resource;
// read on "schema" is not needed (GET /schema/dsl is open to any
// authenticated client). The pseudo-resource "sharedfilters" works the
// same way for saved tree filters: write on it at a group's path makes
// the caller a curator of the filters shared with that group (see
// engine.SavedFilterIsCurator). Neither adds an action; both use write.
const (
	ActionRead        = "read"
	ActionWrite       = "write"
	ActionDelete      = "delete"
	ActionSubscribe   = "subscribe"
	ActionInvoke      = "invoke"
	ActionTransition  = "transition"
	ActionAssign      = "assign"
	ActionChangeOwner = "change_owner"
)

// ValidActions is the closed action vocabulary.
var ValidActions = map[string]bool{
	ActionRead:        true,
	ActionWrite:       true,
	ActionDelete:      true,
	ActionSubscribe:   true,
	ActionInvoke:      true,
	ActionTransition:  true,
	ActionAssign:      true,
	ActionChangeOwner: true,
}

// IsValidAction reports whether action belongs to the closed vocabulary.
// Actions are lower-cased before comparison so stored mixed-case values
// validate the way the resolvers authorize (lower-cased).
func IsValidAction(action string) bool {
	if action == "" {
		return false
	}
	lower := action
	if len(lower) > 0 {
		b := []byte(lower)
		for i, c := range b {
			if c >= 'A' && c <= 'Z' {
				b[i] = c + ('a' - 'A')
			}
		}
		lower = string(b)
	}
	return ValidActions[lower]
}

// Rule is one resolved row from the permission-resolution query: a role
// permission that reaches the request, with the depth of the group it was
// granted on. A grant always reaches the whole subtree beneath its group;
// there is no per-role opt-out.
type Rule struct {
	Effect     Effect
	Conditions json.RawMessage // predicate.Node JSON; empty or null when unconditional
	Depth      int
}

// Conditional reports whether the rule carries a condition that must hold
// for it to apply.
func (r Rule) Conditional() bool {
	return len(r.Conditions) > 0 && string(r.Conditions) != "null"
}

// Query identifies a permission lookup: which user, acting with which action
// on which resource type, against the group whose ltree path is TargetPath.
type Query struct {
	UserID       string
	ResourceType string
	Action       string
	TargetPath   string
}

// RuleResolver runs the permission-resolution query. The engine is given one
// at construction — production wires it to a pgx-backed query, tests to an
// in-memory function — so the engine itself never touches a database.
type RuleResolver func(ctx context.Context, q Query) ([]Rule, error)

// Limit is the ceiling of a credential that can do less than its owner. A request
// is allowed only when the owner's rules allow it and it is within the limit.
type Limit struct {
	Roles    []string // role templates; the request must be one that one of them allows
	InGroups bool     // only in Groups, as ltree paths, and the groups beneath them
	Groups   []string
}

// CeilingResolver reports whether a role made from one of the templates allows
// action on resource. Conditional and deny permissions allow nothing.
type CeilingResolver func(ctx context.Context, templates []string, resource, action string) (bool, error)

// Request is one authorization request.
type Request struct {
	UserID            string
	PermissionVersion int
	ResourceType      string
	Action            string
	TargetPath        string // ltree path of the resource's group; "" if unscoped

	// ActorKind is the caller's kind: human, plugin or service.
	ActorKind string
	// Rows, when non-nil, are the row states a conditional rule is judged
	// against: one row for a create or delete, the stored row and the
	// patched row for an update or ticket action. A conditional allow
	// applies only when it holds for every row; a conditional deny applies
	// when it holds for any row. When nil, conditional rules do not apply
	// and only unconditional rules decide.
	Rows []map[string]any
}
