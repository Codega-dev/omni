package permissions

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// Condition is a parsed ABAC condition: a boolean combination of predicates.
// It is the parsed form of a Rule's Conditions JSON.
type Condition struct {
	Operator string      `json:"operator"` // "and" | "or"
	Rules    []Predicate `json:"rules"`
}

// Predicate is one ABAC leaf test, Attribute <Op> Value. Attribute is a
// namespaced path (user.*, resource.*, env.*); Value is a literal, or a
// "{{namespace.key}}" placeholder resolved against the same attributes.
type Predicate struct {
	Attribute string `json:"attribute"`
	Op        string `json:"op"`
	Value     any    `json:"value"`
}

// Attributes are the three attribute namespaces an ABAC condition reads.
type Attributes struct {
	User     map[string]any
	Resource map[string]any
	Env      map[string]any
}

// lookup resolves a namespaced path such as "resource.amount".
func (a Attributes) lookup(path string) (any, bool) {
	ns, key, ok := strings.Cut(path, ".")
	if !ok {
		return nil, false
	}
	var m map[string]any
	switch ns {
	case "user":
		m = a.User
	case "resource":
		m = a.Resource
	case "env":
		m = a.Env
	default:
		return nil, false
	}
	v, ok := m[key]
	return v, ok
}

// evalCondition reports whether the condition encoded in raw holds for attrs.
func evalCondition(raw json.RawMessage, attrs Attributes) (bool, error) {
	var cond Condition
	if err := json.Unmarshal(raw, &cond); err != nil {
		return false, fmt.Errorf("permissions: invalid condition JSON: %w", err)
	}
	op := strings.ToLower(cond.Operator)
	if op != "and" && op != "or" {
		return false, fmt.Errorf("permissions: condition operator %q must be \"and\" or \"or\"", cond.Operator)
	}
	for _, p := range cond.Rules {
		ok, err := evalPredicate(p, attrs)
		if err != nil {
			return false, err
		}
		if op == "and" && !ok {
			return false, nil
		}
		if op == "or" && ok {
			return true, nil
		}
	}
	// "and" with no failing predicate holds; "or" with no passing one does not.
	return op == "and", nil
}

// evalPredicate evaluates one leaf test. A missing left-hand attribute makes
// the predicate false rather than an error — a condition on resource.x simply
// does not hold when x is absent.
func evalPredicate(p Predicate, attrs Attributes) (bool, error) {
	left, ok := attrs.lookup(p.Attribute)
	if !ok {
		return false, nil
	}
	return compare(left, p.Op, resolvePlaceholder(p.Value, attrs))
}

// resolvePlaceholder replaces a "{{namespace.key}}" string with the attribute
// it names; any other value passes through unchanged.
func resolvePlaceholder(v any, attrs Attributes) any {
	s, ok := v.(string)
	if !ok {
		return v
	}
	if strings.HasPrefix(s, "{{") && strings.HasSuffix(s, "}}") {
		if resolved, ok := attrs.lookup(strings.TrimSpace(s[2 : len(s)-2])); ok {
			return resolved
		}
		return nil
	}
	return v
}

// compare applies one ABAC operator to a resolved pair of values.
func compare(left any, op string, right any) (bool, error) {
	switch op {
	case "eq":
		return equal(left, right), nil
	case "neq":
		return !equal(left, right), nil
	case "lt", "lte", "gt", "gte":
		l, r, err := twoNumbers(left, right, op)
		if err != nil {
			return false, err
		}
		switch op {
		case "lt":
			return l < r, nil
		case "lte":
			return l <= r, nil
		case "gt":
			return l > r, nil
		default:
			return l >= r, nil
		}
	case "in", "nin":
		list, ok := right.([]any)
		if !ok {
			return false, fmt.Errorf("permissions: operator %q needs a list value", op)
		}
		found := false
		for _, item := range list {
			if equal(left, item) {
				found = true
				break
			}
		}
		return found == (op == "in"), nil
	case "between":
		list, ok := right.([]any)
		if !ok || len(list) != 2 {
			return false, fmt.Errorf("permissions: operator \"between\" needs a [low, high] value")
		}
		v, lok := toFloat(left)
		lo, look := toFloat(list[0])
		hi, hook := toFloat(list[1])
		if !lok || !look || !hook {
			return false, fmt.Errorf("permissions: operator \"between\" needs numeric operands")
		}
		return v >= lo && v <= hi, nil
	default:
		return false, fmt.Errorf("permissions: unknown operator %q", op)
	}
}

// equal compares two values, treating any two numbers as equal by value
// regardless of their concrete Go numeric type.
func equal(a, b any) bool {
	if af, ok := toFloat(a); ok {
		bf, ok := toFloat(b)
		return ok && af == bf
	}
	return reflect.DeepEqual(a, b)
}

// twoNumbers coerces both operands of an ordering operator to float64.
func twoNumbers(left, right any, op string) (float64, float64, error) {
	l, lok := toFloat(left)
	r, rok := toFloat(right)
	if !lok || !rok {
		return 0, 0, fmt.Errorf("permissions: operator %q needs numeric operands", op)
	}
	return l, r, nil
}

// toFloat coerces a Go or JSON numeric value to float64.
func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}
