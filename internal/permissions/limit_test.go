package permissions

import (
	"context"
	"slices"
	"testing"
)

// limitedEngine has a person with grants in the groups held, and a ceiling that
// allows what the role "wiki/reader" does: invoking handler:page.
func limitedEngine(limit *Limit, held ...string) *Engine {
	e := New(func(_ context.Context, q Query) ([]Rule, error) {
		for _, g := range held {
			if q.TargetPath == "" || insideBound(g, q.TargetPath) {
				return []Rule{{Effect: EffectAllow}}, nil
			}
		}
		return nil, nil
	})
	e.SetLimits(func(context.Context) *Limit { return limit }, func(_ context.Context, roles []string, resource, action string) (bool, error) {
		return slices.Contains(roles, "wiki/reader") && resource == "handler:page" && action == ActionInvoke, nil
	})
	return e
}

func TestLimit(t *testing.T) {
	reader := []string{"wiki/reader"}
	page := func(target string) Request {
		return Request{UserID: "u", ResourceType: "handler:page", Action: ActionInvoke, TargetPath: target}
	}
	save := Request{UserID: "u", ResourceType: "handler:save", Action: ActionInvoke}
	for _, c := range []struct {
		name  string
		limit *Limit
		held  []string
		req   Request
		want  bool
	}{
		{"no limit", nil, []string{"org"}, save, true},
		{"what the role allows", &Limit{Roles: reader}, []string{"org"}, page(""), true},
		{"what the role does not allow", &Limit{Roles: reader}, []string{"org"}, save, false},
		{"what the person may not do", &Limit{Roles: reader}, nil, page(""), false},
		{"a limit without roles", &Limit{}, []string{"org"}, page(""), false},
		{"a role nobody has heard of", &Limit{Roles: []string{"x/y"}}, []string{"org"}, page(""), false},
		{"in the group", &Limit{Roles: reader, InGroups: true, Groups: []string{"org.a"}}, []string{"org"}, page("org.a.b"), true},
		{"in another group", &Limit{Roles: reader, InGroups: true, Groups: []string{"org.a"}}, []string{"org"}, page("org.b"), false},
		{"in a group whose name starts the same", &Limit{Roles: reader, InGroups: true, Groups: []string{"org.a"}}, []string{"org"}, page("org.ab"), false},
		{"above the group", &Limit{Roles: reader, InGroups: true, Groups: []string{"org.a"}}, []string{"org"}, page("org"), false},
		{"anywhere, held there", &Limit{Roles: reader, InGroups: true, Groups: []string{"org.b", "org.a"}}, []string{"org.a"}, page(""), true},
		{"anywhere, held elsewhere", &Limit{Roles: reader, InGroups: true, Groups: []string{"org.a"}}, []string{"org.b"}, page(""), false},
		{"every group gone", &Limit{Roles: reader, InGroups: true}, []string{"org"}, page(""), false},
		{"an empty path is no group", &Limit{Roles: reader, InGroups: true, Groups: []string{""}}, []string{"org"}, page(""), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := mustAuthorize(t, limitedEngine(c.limit, c.held...), c.req); got != c.want {
				t.Errorf("allowed = %v, want %v", got, c.want)
			}
		})
	}
}

// One person's limited key and their session go through the same cache.
func TestLimit_CacheKeepsThemApart(t *testing.T) {
	var limit *Limit
	e := New(fixedResolver(Rule{Effect: EffectAllow}))
	e.SetLimits(func(context.Context) *Limit { return limit }, func(context.Context, []string, string, string) (bool, error) { return false, nil })
	req := Request{UserID: "u", ResourceType: "handler:save", Action: ActionInvoke}
	for range 2 {
		limit = nil
		if !mustAuthorize(t, e, req) {
			t.Error("the person themselves is refused")
		}
		limit = &Limit{Roles: []string{"wiki/reader"}}
		if mustAuthorize(t, e, req) {
			t.Error("the limited key is let through")
		}
	}
}
