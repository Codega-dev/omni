package permissions

import (
	"context"
	"sort"
	"strings"
)

// Engine answers authorization questions from cached, resolved role rules. It
// is safe for concurrent use.
//
// **invariant:** Authorize is default-deny — it returns true only for a
// request reached by an allow rule and by no applicable deny rule.
// boundSafeResources is the default set of resource types that are safe for a
// caller bound to a group. It is only a default: the engine replaces it from
// the schema at startup through SetBoundSafeResources, so a deployment's
// schema may add to or differ from it.
var boundSafeResources = map[string]bool{
	"grouptemplates":        true,
	"savedviews":            true,
	"ticketattachments":     true,
	"ticketcommentanchors":  true,
	"ticketcommentmentions": true,
	"ticketcomments":        true,
	"ticketlinks":           true,
	"ticketlog":             true,
	"tickettags":            true,
	"tickettemplatehistory": true,
	"tickettemplates":       true,
	"tickets":               true,
	"webapps":               true,
	"webappversions":        true,
	"webappfiles":           true,
}

type Engine struct {
	resolve RuleResolver
	cache   *cache

	// bound resolves the caller's bound group path from the request context.
	bound func(context.Context) string
	// boundSafe reports whether resource is bound-safe for action.
	boundSafe func(resource, action string) bool
	// boundSafeSet holds the configured bound-safe resource types.
	boundSafeSet map[string]bool

	// limit reads the caller's limit from the request context, and ceiling
	// resolves what its roles allow. Both are set by SetLimits.
	limit   func(context.Context) *Limit
	ceiling CeilingResolver
}

// New returns an Engine that resolves rules via resolve. An optional bound
// resolver may be passed as the second argument.
func New(resolve RuleResolver, bound ...func(context.Context) string) *Engine {
	e := &Engine{resolve: resolve, cache: newCache(), boundSafeSet: map[string]bool{}}
	for r := range boundSafeResources {
		e.boundSafeSet[r] = true
	}
	e.boundSafe = e.defaultBoundSafe
	if len(bound) > 0 && bound[0] != nil {
		e.bound = bound[0]
	}
	return e
}

// NewWithBound returns an Engine that resolves rules via resolve and reads
// the bound from ctx through bound.
func NewWithBound(resolve RuleResolver, bound func(context.Context) string) *Engine {
	e := New(resolve)
	e.bound = bound
	return e
}

// Invalidate drops every cached rule set, forcing the next Authorize per
// triple to re-resolve. Callers fire it when the stored rules change
// (rolepermissions / grouproles / memberships writes); the version key alone
// cannot invalidate API-key identities, whose version is constant.
func (e *Engine) Invalidate() {
	e.cache.invalidateAll()
}

// resolveRules returns the cached (or freshly resolved) rule set for req,
// honouring the bound gate and the caller's limit the same way Authorize does. ok
// is false when either denies the request outright, in which case no rules apply.
func (e *Engine) resolveRules(ctx context.Context, req Request) (rules []Rule, ok bool, err error) {
	bound := ""
	if e.bound != nil {
		bound = e.bound(ctx)
	}
	if bound != "" {
		if !e.boundSafeFn()(req.ResourceType, req.Action) {
			return nil, false, nil
		}
		if req.TargetPath != "" && !insideBound(bound, req.TargetPath) {
			return nil, false, nil
		}
	}
	if e.limit != nil {
		if l := e.limit(ctx); l != nil {
			return e.limitedRules(ctx, req, l, bound)
		}
	}
	rules, err = e.rules(ctx, req, req.TargetPath, bound)
	return rules, err == nil, err
}

// limitedRules is resolveRules for a caller whose credential has a limit: no
// rules unless one of the limit's roles allows the request, and then those that
// apply inside the limit's groups. A request that names no group asks whether
// the caller may do it anywhere; for them that is in any of those groups.
func (e *Engine) limitedRules(ctx context.Context, req Request, l *Limit, bound string) ([]Rule, bool, error) {
	allowed, err := e.underCeiling(ctx, l.Roles, req)
	if err != nil || !allowed {
		return nil, false, err
	}
	if !l.InGroups {
		rules, err := e.rules(ctx, req, req.TargetPath, bound)
		return rules, err == nil, err
	}
	if req.TargetPath != "" {
		for _, g := range l.Groups {
			if insideBound(g, req.TargetPath) && g != "" {
				rules, err := e.rules(ctx, req, req.TargetPath, bound)
				return rules, err == nil, err
			}
		}
		return nil, false, nil
	}
	var all []Rule
	for _, g := range l.Groups {
		if g == "" {
			continue
		}
		rules, err := e.rules(ctx, req, g, bound)
		if err != nil {
			return nil, false, err
		}
		all = append(all, rules...)
	}
	return all, true, nil
}

// underCeiling reports whether one of roles allows the request's action on its
// resource, wherever it is.
func (e *Engine) underCeiling(ctx context.Context, roles []string, req Request) (bool, error) {
	if len(roles) == 0 || e.ceiling == nil {
		return false, nil
	}
	// An entry of its own beside the people's: no user id starts with this.
	who := "roles:" + strings.Join(roles, "\x01")
	rules, ok := e.cache.get(who, 0, req.ResourceType, req.Action, "", "")
	if !ok {
		allowed, err := e.ceiling(ctx, roles, req.ResourceType, req.Action)
		if err != nil {
			return false, err
		}
		if allowed {
			rules = []Rule{{Effect: EffectAllow}}
		}
		e.cache.put(who, 0, req.ResourceType, req.Action, "", "", rules)
	}
	return len(rules) > 0, nil
}

// rules returns the rule set for req at targetPath, cached or freshly resolved.
func (e *Engine) rules(ctx context.Context, req Request, targetPath, bound string) ([]Rule, error) {
	rules, ok := e.cache.get(req.UserID, req.PermissionVersion, req.ResourceType, req.Action, targetPath, bound)
	if ok {
		return rules, nil
	}
	rules, err := e.resolve(ctx, Query{
		UserID:       req.UserID,
		ResourceType: req.ResourceType,
		Action:       req.Action,
		TargetPath:   targetPath,
	})
	if err != nil {
		return nil, err
	}
	e.cache.put(req.UserID, req.PermissionVersion, req.ResourceType, req.Action, targetPath, bound, rules)
	return rules, nil
}

// SetLimits makes the engine hold a caller to the limit of their credential, as
// limit reads it from the request context; ceiling says what its roles allow.
func (e *Engine) SetLimits(limit func(context.Context) *Limit, ceiling CeilingResolver) {
	e.limit, e.ceiling = limit, ceiling
}

// HasConditionalRules reports whether any rule resolved for req carries a
// condition, so callers know whether a row must be read to decide.
func (e *Engine) HasConditionalRules(ctx context.Context, req Request) (bool, error) {
	rules, ok, err := e.resolveRules(ctx, req)
	if err != nil || !ok {
		return false, err
	}
	for _, r := range rules {
		if r.Conditional() {
			return true, nil
		}
	}
	return false, nil
}

// Authorize reports whether req is allowed. The rule set for
// (user, version, resource type, action, target path) is cached; the decision itself is
// recomputed every call, because it depends on the resource instance.
func (e *Engine) Authorize(ctx context.Context, req Request) (bool, error) {
	rules, ok, err := e.resolveRules(ctx, req)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	return decide(rules, req)
}

func (e *Engine) SetBoundLookup(fn func(context.Context) string) {
	e.bound = fn
}

func (e *Engine) SetBound(fn func(context.Context) string) {
	e.bound = fn
}

func (e *Engine) SetBoundSafe(fn func(string, string) bool) {
	if fn != nil {
		e.boundSafe = fn
	}
}

func (e *Engine) SetBoundSafeResources(resources []string) {
	e.boundSafeSet = map[string]bool{}
	for _, r := range resources {
		e.boundSafeSet[strings.ToLower(r)] = true
	}
}

func (e *Engine) boundSafeFn() func(string, string) bool {
	if e.boundSafe != nil {
		return e.boundSafe
	}
	return e.defaultBoundSafe
}

func (e *Engine) defaultBoundSafe(resource, action string) bool {
	r := strings.ToLower(resource)
	if r == "webapps" || r == "webappversions" || r == "webappfiles" {
		return action == ActionRead || action == ActionSubscribe
	}
	if e.boundSafeSet != nil {
		return e.boundSafeSet[r]
	}
	return false
}

// BoundDenialReason reports whether a bound caller's request is denied because
// of the bound rather than the resolved rules, and returns a reason string
// naming the bound's path. It consults the default bound-safe set.
func BoundDenialReason(resourceType, action, targetPath, bound string) (string, bool) {
	if bound == "" {
		return "", false
	}
	r := strings.ToLower(resourceType)
	safe := false
	if r == "webapps" || r == "webappversions" || r == "webappfiles" {
		safe = action == ActionRead || action == ActionSubscribe
	} else if boundSafeResources[r] {
		safe = true
	}
	if !safe {
		return "caller limited to " + bound, true
	}
	if targetPath != "" && !insideBound(bound, targetPath) {
		return "caller limited to " + bound, true
	}
	return "", false
}

// BoundDenialReason is also available as a method so the engine's
// schema-derived bound-safe set is consulted.
func (e *Engine) BoundDenialReason(resourceType, action, targetPath, bound string) (string, bool) {
	if bound == "" {
		return "", false
	}
	safe := e.boundSafeFn()(resourceType, action)
	if !safe {
		return "caller limited to " + bound, true
	}
	if targetPath != "" && !insideBound(bound, targetPath) {
		return "caller limited to " + bound, true
	}
	return "", false
}

// decide applies precedence to the resolved rules. An explicit deny — from an
// unconditional rule, or a conditional rule whose condition holds — denies
// outright. Otherwise an applicable allow allows. Nothing applicable denies
// (default deny).
func insideBound(bound, target string) bool {
	if bound == "" {
		return true
	}
	if target == bound {
		return true
	}
	return strings.HasPrefix(target, bound+".")
}

func decide(rules []Rule, req Request) (bool, error) {
	// Deepest group first, so the most specific grant is considered first.
	// Precedence is deny-wins regardless, but the order keeps evaluation and
	// any future depth-sensitive logic deterministic.
	ordered := append([]Rule(nil), rules...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Depth > ordered[j].Depth })

	sawAllow := false
	for _, r := range ordered {
		applies := true
		if r.Conditional() {
			if len(req.Rows) == 0 {
				// A conditional rule cannot be evaluated without a row,
				// so it does not apply.
				applies = false
			} else if r.Effect == EffectDeny {
				// A conditional deny applies when it holds for either row.
				applies = false
				for _, row := range req.Rows {
					match, err := EvalCondition(r.Conditions, row, req.UserID, req.ActorKind)
					if err != nil {
						return false, err
					}
					if match {
						applies = true
						break
					}
				}
				if !applies {
					continue
				}
			} else {
				// A conditional allow applies only when it holds for both rows.
				for _, row := range req.Rows {
					match, err := EvalCondition(r.Conditions, row, req.UserID, req.ActorKind)
					if err != nil {
						return false, err
					}
					if !match {
						applies = false
						break
					}
				}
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
