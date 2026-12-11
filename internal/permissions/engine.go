package permissions

import (
	"context"
	"sort"
)

// Engine answers authorization questions from cached, resolved role rules. It
// is safe for concurrent use.
//
// **invariant:** Authorize is default-deny — it returns true only for a
// request reached by an allow rule and by no applicable deny rule.
type Engine struct {
	resolve RuleResolver
	cache   *cache
}

// New returns an Engine that resolves rules via resolve.
func New(resolve RuleResolver) *Engine {
	return &Engine{resolve: resolve, cache: newCache()}
}

// Invalidate drops every cached rule set, forcing the next Authorize per
// triple to re-resolve. Callers fire it when the stored rules change
// (rolepermissions / grouproles / memberships writes); the version key alone
// cannot invalidate API-key identities, whose version is constant.
func (e *Engine) Invalidate() {
	e.cache.invalidateAll()
}

// Authorize reports whether req is allowed. The rule set for
// (user, version, resource type, action, target path) is cached; the decision itself is
// recomputed every call, because it depends on the resource instance.
func (e *Engine) Authorize(ctx context.Context, req Request) (bool, error) {
	rules, ok := e.cache.get(req.UserID, req.PermissionVersion, req.ResourceType, req.Action, req.TargetPath)
	if !ok {
		var err error
		rules, err = e.resolve(ctx, Query{
			UserID:       req.UserID,
			ResourceType: req.ResourceType,
			Action:       req.Action,
			TargetPath:   req.TargetPath,
		})
		if err != nil {
			return false, err
		}
		e.cache.put(req.UserID, req.PermissionVersion, req.ResourceType, req.Action, req.TargetPath, rules)
	}
	return decide(rules, req)
}

// decide applies precedence to the resolved rules. An explicit deny — from an
// unconditional rule, or a conditional rule whose condition holds — denies
// outright. Otherwise an applicable allow allows. Nothing applicable denies
// (default deny).
func decide(rules []Rule, req Request) (bool, error) {
	// Deepest group first, so the most specific grant is considered first.
	// Precedence is deny-wins regardless, but the order keeps evaluation and
	// any future depth-sensitive logic deterministic.
	ordered := append([]Rule(nil), rules...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Depth > ordered[j].Depth })

	attrs := Attributes{User: req.User, Resource: req.Resource, Env: req.Env}
	sawAllow := false
	for _, r := range ordered {
		applies := true
		if r.Conditional() {
			if req.Resource == nil {
				// A conditional rule cannot be evaluated without a resource
				// instance, so it does not apply.
				applies = false
			} else {
				match, err := evalCondition(r.Conditions, attrs)
				if err != nil {
					return false, err
				}
				applies = match
			}
		}
		if !applies {
			continue
		}
		if r.Effect == EffectDeny {
			return false, nil // deny wins
		}
		sawAllow = true
	}
	return sawAllow, nil
}
