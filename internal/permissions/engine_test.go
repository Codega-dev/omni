package permissions

import (
	"context"
	"encoding/json"
	"testing"
)

// fixedResolver returns the same rules for every query.
func fixedResolver(rules ...Rule) RuleResolver {
	return func(context.Context, Query) ([]Rule, error) { return rules, nil }
}

func mustAuthorize(t *testing.T, e *Engine, req Request) bool {
	t.Helper()
	ok, err := e.Authorize(context.Background(), req)
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	return ok
}

func TestAuthorize_DefaultDeny(t *testing.T) {
	e := New(fixedResolver())
	if mustAuthorize(t, e, Request{UserID: "u", ResourceType: "invoice", Action: "read"}) {
		t.Error("no rules should deny by default")
	}
}

func TestAuthorize_UnconditionalAllow(t *testing.T) {
	e := New(fixedResolver(Rule{Effect: EffectAllow}))
	if !mustAuthorize(t, e, Request{UserID: "u", ResourceType: "invoice", Action: "read"}) {
		t.Error("an unconditional allow should allow")
	}
}

func TestAuthorize_DenyWins(t *testing.T) {
	// An allow and a deny, deny at a shallower depth — deny still wins.
	e := New(fixedResolver(
		Rule{Effect: EffectAllow, Depth: 5},
		Rule{Effect: EffectDeny, Depth: 1},
	))
	if mustAuthorize(t, e, Request{UserID: "u", ResourceType: "invoice", Action: "read"}) {
		t.Error("an explicit deny must outrank an allow regardless of depth")
	}
}

func TestAuthorize_ConditionalNeedsResource(t *testing.T) {
	cond := `{"operator":"and","rules":[{"attribute":"resource.amount","op":"lte","value":100}]}`
	e := New(fixedResolver(Rule{Effect: EffectAllow, Conditions: json.RawMessage(cond)}))
	// No resource instance → the conditional rule cannot apply → default deny.
	if mustAuthorize(t, e, Request{UserID: "u", ResourceType: "invoice", Action: "read"}) {
		t.Error("a conditional rule must not apply without a resource instance")
	}
}

func TestAuthorize_ConditionalAllow(t *testing.T) {
	// The condition tree from the design's worked example.
	cond := `{"operator":"and","rules":[
		{"attribute":"resource.amount","op":"lte","value":50000},
		{"attribute":"resource.owner_id","op":"eq","value":"{{user.id}}"}]}`
	e := New(fixedResolver(Rule{Effect: EffectAllow, Conditions: json.RawMessage(cond)}))
	base := Request{
		UserID: "u1", PermissionVersion: 1, ResourceType: "invoice", Action: "approve",
		User: map[string]any{"id": "u1"},
	}

	match := base
	match.Resource = map[string]any{"amount": 1000.0, "owner_id": "u1"}
	if !mustAuthorize(t, e, match) {
		t.Error("a matching resource should satisfy the condition and allow")
	}

	overLimit := base
	overLimit.Resource = map[string]any{"amount": 999999.0, "owner_id": "u1"}
	if mustAuthorize(t, e, overLimit) {
		t.Error("an over-limit amount should fail the condition and deny")
	}

	otherOwner := base
	otherOwner.Resource = map[string]any{"amount": 1000.0, "owner_id": "u2"}
	if mustAuthorize(t, e, otherOwner) {
		t.Error("a different owner should fail the placeholder predicate and deny")
	}
}

func TestAuthorize_ConditionalDenyWins(t *testing.T) {
	cond := `{"operator":"and","rules":[{"attribute":"resource.flagged","op":"eq","value":true}]}`
	e := New(fixedResolver(
		Rule{Effect: EffectAllow},
		Rule{Effect: EffectDeny, Conditions: json.RawMessage(cond)},
	))
	req := Request{
		UserID: "u", PermissionVersion: 1, ResourceType: "invoice", Action: "read",
		Resource: map[string]any{"flagged": true},
	}
	if mustAuthorize(t, e, req) {
		t.Error("a conditional deny whose condition holds must outrank the allow")
	}
}

func TestAuthorize_CachesByVersion(t *testing.T) {
	calls := 0
	e := New(func(context.Context, Query) ([]Rule, error) {
		calls++
		return []Rule{{Effect: EffectAllow}}, nil
	})
	req := Request{UserID: "u1", PermissionVersion: 1, ResourceType: "invoice", Action: "read"}

	for i := 0; i < 3; i++ {
		if !mustAuthorize(t, e, req) {
			t.Fatal("expected allow")
		}
	}
	if calls != 1 {
		t.Errorf("resolver called %d times, want 1 — the rule set should be cached", calls)
	}

	req.PermissionVersion = 2
	mustAuthorize(t, e, req)
	if calls != 2 {
		t.Errorf("resolver called %d times, want 2 — a version bump must miss the cache", calls)
	}
}

func TestInvalidate_ForcesReResolve(t *testing.T) {
	calls := 0
	rules := []Rule{} // starts empty: default deny
	e := New(func(context.Context, Query) ([]Rule, error) {
		calls++
		return rules, nil
	})
	// API-key identities never bump PermissionVersion — it stays constant.
	req := Request{UserID: "u1", PermissionVersion: 0, ResourceType: "ticketcomments", Action: "read"}

	if mustAuthorize(t, e, req) {
		t.Fatal("expected deny before any grant exists")
	}
	rules = []Rule{{Effect: EffectAllow}}
	if mustAuthorize(t, e, req) {
		t.Fatal("grant must not be visible yet — the empty rule set is cached")
	}

	e.Invalidate()
	if !mustAuthorize(t, e, req) {
		t.Error("Invalidate must force a re-resolve that sees the new grant")
	}
	if calls != 2 {
		t.Errorf("resolver called %d times, want 2 (initial + post-invalidate)", calls)
	}
}

func TestAuthorize_ResolverError(t *testing.T) {
	e := New(func(context.Context, Query) ([]Rule, error) {
		return nil, context.DeadlineExceeded
	})
	if _, err := e.Authorize(context.Background(), Request{UserID: "u"}); err == nil {
		t.Error("a resolver error must propagate")
	}
}

func TestAuthorizeBound(t *testing.T) {
	bound := "system.acme"
	e := NewWithBound(fixedResolver(Rule{Effect: EffectAllow}), func(context.Context) string { return bound })

	must := func(req Request) bool { return mustAuthorize(t, e, req) }

	// bound-safe table, empty target path: decided as for unbound.
	if !must(Request{UserID: "u", PermissionVersion: 1, ResourceType: "tickets", Action: "read"}) {
		t.Error("bound-safe empty path should allow")
	}
	// target path equal to bound and beneath: decided as unbound.
	if !must(Request{UserID: "u", PermissionVersion: 1, ResourceType: "tickets", Action: "read", TargetPath: "system.acme"}) {
		t.Error("target == bound should allow")
	}
	if !must(Request{UserID: "u", PermissionVersion: 1, ResourceType: "tickets", Action: "read", TargetPath: "system.acme.child"}) {
		t.Error("target beneath bound should allow")
	}
	// outside, sibling, ancestor denied even with allow rule.
	for _, tp := range []string{"system.other", "system.other.child", "system"} {
		if must(Request{UserID: "u", PermissionVersion: 1, ResourceType: "tickets", Action: "read", TargetPath: tp}) {
			t.Errorf("target %s should be denied", tp)
		}
	}
	// unbound-safe resources denied.
	for _, r := range []string{"users", "apikeys", "memberships", "rolepermissions", "groups", "plugins", "auditevents", "personalnotes", "handler:x", "schema", "sharedfilters"} {
		for _, a := range []string{"read", "write"} {
			if must(Request{UserID: "u", PermissionVersion: 1, ResourceType: r, Action: a}) {
				t.Errorf("%s %s should be denied", r, a)
			}
		}
	}
	// webapps: read allowed, write denied.
	if !must(Request{UserID: "u", PermissionVersion: 1, ResourceType: "webapps", Action: "read"}) {
		t.Error("webapps read should allow")
	}
	if must(Request{UserID: "u", PermissionVersion: 1, ResourceType: "webapps", Action: "write"}) {
		t.Error("webapps write should deny")
	}
}

func TestAuthorizeBoundDoesNotShareCache(t *testing.T) {
	run := func(firstBound, secondBound string, firstExpect, secondExpect bool) {
		bound := firstBound
		e := NewWithBound(fixedResolver(Rule{Effect: EffectAllow}), func(context.Context) string { return bound })
		req := Request{UserID: "u", PermissionVersion: 1, ResourceType: "tickets", Action: "read", TargetPath: "system.other"}
		got1 := mustAuthorize(t, e, req)
		if got1 != firstExpect {
			t.Errorf("first call: got %v want %v", got1, firstExpect)
		}
		bound = secondBound
		got2 := mustAuthorize(t, e, req)
		if got2 != secondExpect {
			t.Errorf("second call: got %v want %v", got2, secondExpect)
		}
	}
	run("", "system.acme", true, false)
	run("system.acme", "", false, true)
}
