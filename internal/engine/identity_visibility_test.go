package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
	"example.com/omni/internal/permissions"
)

const (
	ivGSystem  = "00000000-0000-0000-0000-00000000e001"
	ivGAcme    = "00000000-0000-0000-0000-00000000e002"
	ivGSales   = "00000000-0000-0000-0000-00000000e003"
	ivGSupport = "00000000-0000-0000-0000-00000000e004"
	ivGGlobex  = "00000000-0000-0000-0000-00000000e005"
	ivGOther   = "00000000-0000-0000-0000-00000000e006"
)

const (
	ivUSales   = "00000000-0000-0000-0000-00000000f001"
	ivUAcme    = "00000000-0000-0000-0000-00000000f002"
	ivUGlobex  = "00000000-0000-0000-0000-00000000f003"
	ivUSystem  = "00000000-0000-0000-0000-00000000f004"
	ivUSupport = "00000000-0000-0000-0000-00000000f005"
	ivUGlobexO = "00000000-0000-0000-0000-00000000f006"
	ivUNone    = "00000000-0000-0000-0000-00000000f007"
	// ivUPlugin is a plugin service account holding its grants in the root
	// group, the way a plugin:<name> role is held (bootstrap).
	ivUPlugin = "00000000-0000-0000-0000-00000000f008"
	// ivGPersonal is another person's personal group under system.acme.
	ivGPersonal = "00000000-0000-0000-0000-00000000e007"
)

const (
	ivRSales   = "00000000-0000-0000-0000-00000000d001"
	ivRSupport = "00000000-0000-0000-0000-00000000d002"
	ivRGlobex  = "00000000-0000-0000-0000-00000000d003"
	ivRAcme    = "00000000-0000-0000-0000-00000000d004"
	ivRSystem  = "00000000-0000-0000-0000-00000000d005"
	ivROther   = "00000000-0000-0000-0000-00000000d006"
)

var ivSets = map[string]GroupSet{
	ivUSales:   {Direct: []string{ivGSales}, Visible: []string{ivGSales}, Ancestors: []string{ivGAcme, ivGSystem}},
	ivUAcme:    {Direct: []string{ivGAcme}, Visible: []string{ivGAcme}, Ancestors: []string{ivGSystem}},
	ivUGlobex:  {Direct: []string{ivGGlobex}, Visible: []string{ivGGlobex}, Ancestors: []string{ivGSystem}},
	ivUSystem:  {Direct: []string{ivGSystem}, Visible: []string{ivGSystem}, Ancestors: []string{}},
	ivUSupport: {Direct: []string{ivGSupport}, Visible: []string{ivGSupport}, Ancestors: []string{ivGAcme, ivGSystem}},
	ivUGlobexO: {Direct: []string{ivGGlobex}, Visible: []string{ivGGlobex}, Ancestors: []string{ivGSystem}},
	ivUNone:    {Direct: []string{}, Visible: []string{}, Ancestors: []string{}},
	ivUPlugin:  {Direct: []string{}, Visible: []string{}, Ancestors: []string{}},
}

var ivSchema = func() func(t *testing.T) ir.Schema {
	var s ir.Schema
	var err error
	parsed := false
	return func(t *testing.T) ir.Schema {
		t.Helper()
		if !parsed {
			s, err = parser.ParseDir("../../schema")
			parsed = true
		}
		if err != nil {
			t.Fatalf("ParseDir: %v", err)
		}
		return s
	}
}()

func ivPerms(systemUserID string) *permissions.Engine {
	return permissions.New(func(_ context.Context, q permissions.Query) ([]permissions.Rule, error) {
		identityTables := map[string]bool{
			"groups": true, "grouproles": true, "rolepermissions": true, "memberships": true,
			"signuprules": true, "users": true, "apikeys": true, "oauthidentities": true,
			"oauthgrants": true, "oauthclients": true,
		}
		if !identityTables[q.ResourceType] {
			return nil, nil
		}
		if q.Action != "read" && q.Action != "subscribe" {
			return nil, nil
		}
		if q.TargetPath == "" {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
		}
		if q.TargetPath == rootGroupPath && (q.UserID == systemUserID || q.UserID == ivUPlugin) {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
		}
		return nil, nil
	})
}

type ivFixture struct {
	schema graphql.Schema
	hub    *eventbus.Hub
	src    *stubSource
	hooks  *Hooks
	perms  *permissions.Engine
}

func newIVFixture(t *testing.T) *ivFixture {
	t.Helper()
	s := ivSchema(t)
	src := &stubSource{rows: map[string][]map[string]any{
		"Groups": {
			{"id": ivGSystem, "name": "system", "path": "system", "kind": "system", "owner_user_id": nil},
			{"id": ivGAcme, "name": "acme", "path": "system.acme", "kind": "user", "owner_user_id": nil},
			{"id": ivGSales, "name": "sales", "path": "system.acme.sales", "kind": "user", "owner_user_id": nil},
			{"id": ivGSupport, "name": "support", "path": "system.acme.support", "kind": "user", "owner_user_id": nil},
			{"id": ivGGlobex, "name": "globex", "path": "system.globex", "kind": "user", "owner_user_id": nil},
			{"id": ivGOther, "name": "other", "path": "other", "kind": "user", "owner_user_id": nil},
			{"id": ivGPersonal, "name": "personal", "path": "system.acme.p_globex", "kind": "personal", "owner_user_id": ivUGlobex},
		},
		"Users": {
			{"id": ivUSales, "name": "Sales User", "email": "sales@x", "kind": "human", "disabled": false},
			{"id": ivUAcme, "name": "Acme User", "email": "acme@x", "kind": "human", "disabled": false},
			{"id": ivUGlobex, "name": "Globex User", "email": "globex@x", "kind": "human", "disabled": false},
			{"id": ivUSystem, "name": "System User", "email": "system@x", "kind": "human", "disabled": false},
			{"id": ivUSupport, "name": "Support User", "email": "support@x", "kind": "human", "disabled": false},
			{"id": ivUGlobexO, "name": "Globex Only", "email": "globexo@x", "kind": "human", "disabled": false},
			{"id": ivUNone, "name": "No Membership", "email": "none@x", "kind": "human", "disabled": false},
		},
		"GroupRoles": {
			{"id": ivRSales, "group_id": ivGSales, "name": "sales-role"},
			{"id": ivRSupport, "group_id": ivGSupport, "name": "support-role"},
			{"id": ivRGlobex, "group_id": ivGGlobex, "name": "globex-role"},
			{"id": ivRAcme, "group_id": ivGAcme, "name": "acme-role"},
			{"id": ivRSystem, "group_id": ivGSystem, "name": "system-role"},
			{"id": ivROther, "group_id": ivGOther, "name": "other-role"},
		},
		"RolePermissions": {
			{"id": "rp-sales", "group_role_id": ivRSales, "resource": "tickets", "action": "read", "effect": "allow"},
			{"id": "rp-support", "group_role_id": ivRSupport, "resource": "tickets", "action": "read", "effect": "allow"},
			{"id": "rp-globex", "group_role_id": ivRGlobex, "resource": "tickets", "action": "read", "effect": "allow"},
		},
		"Memberships": {
			{"id": "m-sales", "user_id": ivUSales, "group_id": ivGSales, "group_role_id": ivRSales},
			{"id": "m-acme", "user_id": ivUAcme, "group_id": ivGAcme, "group_role_id": ivRAcme},
			{"id": "m-globex", "user_id": ivUGlobex, "group_id": ivGGlobex, "group_role_id": ivRGlobex},
			{"id": "m-system", "user_id": ivUSystem, "group_id": ivGSystem, "group_role_id": ivRSystem},
			{"id": "m-support", "user_id": ivUSupport, "group_id": ivGSupport, "group_role_id": ivRSupport},
			{"id": "m-globexo", "user_id": ivUGlobexO, "group_id": ivGGlobex, "group_role_id": ivRGlobex},
		},
		"SignupRules": {
			{"id": "sr-global", "group_id": nil, "domain": "*", "effect": "allow", "role_id": nil},
			{"id": "sr-acme", "group_id": ivGAcme, "domain": "acme.com", "effect": "allow", "role_id": ivRAcme},
		},
		"ApiKeys": {
			{"id": "ak-sales", "user_id": ivUSales, "key_hash": "h1", "name": "k1"},
			{"id": "ak-other", "user_id": ivUGlobex, "key_hash": "h2", "name": "k2"},
		},
		"OAuthIdentities": {
			{"id": "oi-sales", "user_id": ivUSales, "provider": "google", "subject": "s1"},
			{"id": "oi-other", "user_id": ivUGlobex, "provider": "google", "subject": "s2"},
		},
		"OAuthGrants": {
			{"id": "og-sales", "client_id": "c1", "user_id": ivUSales, "refresh_hash": "r1", "resource": "x", "expires_at": "2030-01-01T00:00:00Z"},
			{"id": "og-other", "client_id": "c1", "user_id": ivUGlobex, "refresh_hash": "r2", "resource": "x", "expires_at": "2030-01-01T00:00:00Z"},
		},
		"OAuthClients": {
			{"id": "oc-1", "client_id": "c1", "name": "client", "redirect_uris": []any{}, "created_at": "2020-01-01T00:00:00Z"},
		},
	}}
	resolver := func(ctx context.Context) (GroupSet, error) {
		u, _ := auth.UserFromContext(ctx)
		if s, ok := ivSets[u.ID]; ok {
			return s, nil
		}
		return GroupSet{}, nil
	}
	perms := ivPerms(ivUSystem)
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterIdentityVisibility(s, hooks, src, resolver, perms)
	hub := eventbus.NewHub()
	gs, err := BuildGraphQLSchemaWithGroups(s, src, hubAdapter{hub: hub}, hooks, resolver, nil, nil, perms)
	if err != nil {
		t.Fatalf("build schema: %v", err)
	}
	return &ivFixture{schema: gs, hub: hub, src: src, hooks: hooks, perms: perms}
}

func ivCtx(id string) context.Context {
	if id == ivUPlugin {
		return auth.WithUser(context.Background(), auth.User{ID: id, Kind: "plugin"})
	}
	return auth.WithUser(context.Background(), auth.User{ID: id, Kind: "human"})
}

func (f *ivFixture) do(user, q string) string {
	res := graphql.Do(graphql.Params{Schema: f.schema, RequestString: q, Context: ivCtx(user)})
	b, _ := json.Marshal(res)
	return string(b)
}

// ivListIDs runs a list query `query { <table>s { id } }` style? We'll pass full query.
func ivRun(f *ivFixture, user, q string) *graphql.Result {
	return graphql.Do(graphql.Params{Schema: f.schema, RequestString: q, Context: ivCtx(user)})
}

func ivIDsFromResult(res *graphql.Result, key string) []string {
	out := []string{}
	if res == nil || res.Data == nil {
		return out
	}
	// res.Data is map[string]any
	m, _ := res.Data.(map[string]any)
	arr, _ := m[key].([]any)
	for _, e := range arr {
		em, _ := e.(map[string]any)
		if id, ok := em["id"]; ok {
			out = append(out, fmt.Sprint(id))
		}
	}
	return out
}

var _ = time.Second

// TestIdentityOrgPaths_RootPersonalGroupIsNotAnOrg pins rule 4 for
// identityOrgPaths: a personal group directly under the root has the
// same path shape as an org (system.<one label>), but it is not one.
// The unit test drives identityOrgPaths directly because the fixture's
// resolver never puts a personal group in Direct — groupSetForUser
// keeps personal groups out of Direct, so the integration path cannot
// reach this branch — and the org must come from the personal group's
// org_id instead of the path shape.
func TestIdentityOrgPaths_RootPersonalGroupIsNotAnOrg(t *testing.T) {
	groups := map[string]groupInfo{
		"root":     {path: "system", kind: "system"},
		"personal": {path: "system.p_abc", kind: "personal", orgID: "root"},
		"acme":     {path: "system.acme", kind: "user"},
	}
	set := GroupSet{Direct: []string{"personal"}}
	orgs := identityOrgPaths(set, groups)
	if orgs["system.p_abc"] {
		t.Errorf("personal group path treated as org: %v", orgs)
	}
	if !orgs["system"] {
		t.Errorf("org resolved from org_id missing: %v", orgs)
	}
	// A direct membership in the root still gives the root as org.
	if orgs := identityOrgPaths(GroupSet{Direct: []string{"root"}}, groups); !orgs["system"] {
		t.Errorf("root membership: %v", orgs)
	}
	// A personal group under an ordinary org resolves to that org.
	groups["acmePersonal"] = groupInfo{path: "system.acme.p_abc", kind: "personal", orgID: "acme"}
	if orgs := identityOrgPaths(GroupSet{Direct: []string{"acmePersonal"}}, groups); !orgs["system.acme"] {
		t.Errorf("personal under org: %v", orgs)
	}
}

func TestIdentityVisibility_GroupsList(t *testing.T) {
	f := newIVFixture(t)
	res := ivRun(f, ivUSales, `{ groups { id } }`)
	ids := ivIDsFromResult(res, "groups")
	want := []string{ivGSystem, ivGAcme, ivGSales, ivGSupport}
	if len(ids) != len(want) {
		t.Fatalf("got %v want %v", ids, want)
	}
	for _, w := range want {
		if !contains(ids, w) {
			t.Errorf("missing %s in %v", w, ids)
		}
	}
	for _, bad := range []string{ivGGlobex, ivGOther, ivGPersonal} {
		if contains(ids, bad) {
			t.Errorf("unexpected %s in %v", bad, ids)
		}
	}
	// ivGPersonal (another person's personal group under system.acme) is excluded above.
	own := ivIDsFromResult(ivRun(f, ivUGlobex, `{ groups { id } }`), "groups")
	if !contains(own, ivGPersonal) {
		t.Errorf("owner does not see their own personal group: %v", own)
	}
}

func TestIdentityVisibility_RolesAndPerms(t *testing.T) {
	f := newIVFixture(t)
	res := ivRun(f, ivUSales, `{ groupRoles { id } }`)
	ids := ivIDsFromResult(res, "groupRoles")
	// roles in system, acme, sales, support visible; globex and other not
	for _, bad := range []string{ivRGlobex, ivROther} {
		if contains(ids, bad) {
			t.Errorf("unexpected role %s", bad)
		}
	}
	if !contains(ids, ivRSupport) {
		t.Errorf("missing support role")
	}
	res2 := ivRun(f, ivUSales, `{ rolePermissions { id } }`)
	ids2 := ivIDsFromResult(res2, "rolePermissions")
	if contains(ids2, "rp-globex") {
		t.Errorf("globex role permission leaked")
	}
	if !contains(ids2, "rp-support") {
		t.Errorf("missing support role permission")
	}
}

func TestIdentityVisibility_Memberships(t *testing.T) {
	f := newIVFixture(t)
	res := ivRun(f, ivUSales, `{ memberships { id } }`)
	ids := ivIDsFromResult(res, "memberships")
	for _, want := range []string{"m-sales", "m-acme", "m-system"} {
		if !contains(ids, want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, bad := range []string{"m-support", "m-globex", "m-globexo"} {
		if contains(ids, bad) {
			t.Errorf("unexpected %s", bad)
		}
	}
}

func TestIdentityVisibility_Users(t *testing.T) {
	f := newIVFixture(t)
	res := ivRun(f, ivUSales, `{ users { id } }`)
	ids := ivIDsFromResult(res, "users")
	for _, want := range []string{ivUSales, ivUAcme, ivUSystem} {
		if !contains(ids, want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, bad := range []string{ivUGlobex, ivUGlobexO, ivUNone, ivUSupport} {
		if contains(ids, bad) {
			t.Errorf("unexpected %s", bad)
		}
	}
}

func TestIdentityVisibility_SignupRules(t *testing.T) {
	f := newIVFixture(t)
	// root reader (system user) sees global rule
	res := ivRun(f, ivUSystem, `{ signupRules { id } }`)
	ids := ivIDsFromResult(res, "signupRules")
	if !contains(ids, "sr-global") {
		t.Errorf("root reader missing global signup rule: %v", ids)
	}
	// acme caller does not see global rule
	res2 := ivRun(f, ivUAcme, `{ signupRules { id } }`)
	ids2 := ivIDsFromResult(res2, "signupRules")
	if contains(ids2, "sr-global") {
		t.Errorf("non-root saw global signup rule: %v", ids2)
	}
}

func TestIdentityVisibility_OwnRowsAndClients(t *testing.T) {
	f := newIVFixture(t)
	res := ivRun(f, ivUSales, `{ apiKeys { id } }`)
	ids := ivIDsFromResult(res, "apiKeys")
	if len(ids) != 1 || ids[0] != "ak-sales" {
		t.Errorf("apiKeys = %v", ids)
	}
	res = ivRun(f, ivUSales, `{ oAuthIdentities { id } }`)
	ids = ivIDsFromResult(res, "oAuthIdentities")
	if len(ids) != 1 || ids[0] != "oi-sales" {
		t.Errorf("oauthidentities = %v", ids)
	}
	res = ivRun(f, ivUSales, `{ oAuthGrants { id } }`)
	ids = ivIDsFromResult(res, "oAuthGrants")
	if len(ids) != 1 || ids[0] != "og-sales" {
		t.Errorf("oauthgrants = %v", ids)
	}
	res = ivRun(f, ivUSales, `{ oAuthClients { id } }`)
	ids = ivIDsFromResult(res, "oAuthClients")
	if len(ids) != 0 {
		t.Errorf("oauthclients should be empty for non-root: %v", ids)
	}
	// root reader (system) sees all
	res = ivRun(f, ivUSystem, `{ apiKeys { id } }`)
	ids = ivIDsFromResult(res, "apiKeys")
	if len(ids) != 2 {
		t.Errorf("root apiKeys = %v", ids)
	}
	res = ivRun(f, ivUSystem, `{ oAuthClients { id } }`)
	ids = ivIDsFromResult(res, "oAuthClients")
	if len(ids) != 1 {
		t.Errorf("root oauthclients = %v", ids)
	}
}

func TestIdentityVisibility_SingleRowAndAggregate(t *testing.T) {
	f := newIVFixture(t)
	// A hidden row answers exactly as an id that does not exist: the same
	// null, the same absence of errors, so existence does not leak.
	hidden := ivRun(f, ivUSales, `{ usersByID(id: "`+ivUGlobex+`") { id } }`)
	missing := ivRun(f, ivUSales, `{ usersByID(id: "00000000-0000-0000-0000-000000000000") { id } }`)
	hb, _ := json.Marshal(hidden)
	mb, _ := json.Marshal(missing)
	if string(hb) != string(mb) {
		t.Fatalf("hidden row answered %s, missing id answered %s; want identical", hb, mb)
	}
	if len(hidden.Errors) != 0 {
		t.Fatalf("hidden row returned errors: %s", hb)
	}
	if m, _ := hidden.Data.(map[string]any); m == nil || m["usersByID"] != nil {
		t.Fatalf("hidden row data = %s, want usersByID null", hb)
	}
	// A visible row still reads.
	own := ivRun(f, ivUSales, `{ usersByID(id: "`+ivUSales+`") { id } }`)
	if m, _ := own.Data.(map[string]any); len(own.Errors) != 0 || m["usersByID"] == nil {
		t.Fatalf("own row not readable: %+v", own)
	}
	// aggregate count equals visible rows
	res3 := ivRun(f, ivUSales, `{ usersAggregate { aggregate { count } } }`)
	m, _ := res3.Data.(map[string]any)
	agg, _ := m["usersAggregate"].(map[string]any)
	inner, _ := agg["aggregate"].(map[string]any)
	cnt := 0
	switch v := inner["count"].(type) {
	case float64:
		cnt = int(v)
	case int:
		cnt = v
	case int64:
		cnt = int(v)
	}
	if cnt != 3 {
		t.Fatalf("count = %d, want 3", cnt)
	}
}

func TestIdentityVisibility_Subscription(t *testing.T) {
	s := ivSchema(t)
	hub := eventbus.NewHub()
	src := &hubPublishingSource{hub: hub, stubSource: stubSource{rows: map[string][]map[string]any{
		"Groups": {
			{"id": ivGSystem, "name": "system", "path": "system", "kind": "system", "owner_user_id": nil},
			{"id": ivGAcme, "name": "acme", "path": "system.acme", "kind": "user", "owner_user_id": nil},
			{"id": ivGSales, "name": "sales", "path": "system.acme.sales", "kind": "user", "owner_user_id": nil},
			{"id": ivGSupport, "name": "support", "path": "system.acme.support", "kind": "user", "owner_user_id": nil},
			{"id": ivGGlobex, "name": "globex", "path": "system.globex", "kind": "user", "owner_user_id": nil},
		},
		"Users": {
			{"id": ivUSales, "name": "Sales User", "email": "sales@x", "kind": "human", "disabled": false},
			{"id": ivUGlobex, "name": "Globex User", "email": "globex@x", "kind": "human", "disabled": false},
		},
		"GroupRoles": {
			{"id": ivRSales, "group_id": ivGSales, "name": "sales-role"},
			{"id": ivRGlobex, "group_id": ivGGlobex, "name": "globex-role"},
		},
		"Memberships": {},
	}}}
	resolver := func(ctx context.Context) (GroupSet, error) {
		u, _ := auth.UserFromContext(ctx)
		if st, ok := ivSets[u.ID]; ok {
			return st, nil
		}
		return GroupSet{}, nil
	}
	perms := ivPerms(ivUSystem)
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterIdentityVisibility(s, hooks, src, resolver, perms)
	gs, err := BuildGraphQLSchemaWithGroups(s, src, hubAdapter{hub: hub}, hooks, resolver, nil, nil, perms)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	ctx := ivCtx(ivUSales)
	sub := graphql.Subscribe(graphql.Params{Schema: gs, Context: ctx,
		RequestString: `subscription { membershipsEvents { eventType resourceType resourceID } }`})
	waitUntil(t, time.Second, func() bool { return hub.SubscriberCount() == 1 })

	// create in globex first (should be filtered)
	qg := `mutation { createMemberships(input: {userId: "` + ivUGlobex + `", groupId: "` + ivGGlobex + `", groupRoleId: "` + ivRGlobex + `"}) { id } }`
	resg := graphql.Do(graphql.Params{Schema: gs, RequestString: qg, Context: ivCtx(ivUSales)})
	if len(resg.Errors) > 0 {
		t.Fatalf("create globex: %v", resg.Errors)
	}
	// create in sales (fence, should be delivered)
	qs := `mutation { createMemberships(input: {userId: "` + ivUGlobex + `", groupId: "` + ivGSales + `", groupRoleId: "` + ivRSales + `"}) { id } }`
	ress := graphql.Do(graphql.Params{Schema: gs, RequestString: qs, Context: ivCtx(ivUSales)})
	if len(ress.Errors) > 0 {
		t.Fatalf("create sales: %v", ress.Errors)
	}

	ev := nextEvent(t, sub, "membershipsEvents")
	if ev["resourceID"] != "new-2" {
		t.Fatalf("first delivered event = %v, want the sales (new-2) event; globex event leaked", ev["resourceID"])
	}
}

// Step 4: a caller with no identity sees nothing, and reads as a missing row.
func TestIdentityVisibility_NoCallerSeesNothing(t *testing.T) {
	f := newIVFixture(t)
	for _, c := range []struct{ q, key string }{
		{`{ users { id } }`, "users"}, {`{ groups { id } }`, "groups"},
		{`{ memberships { id } }`, "memberships"}, {`{ oAuthClients { id } }`, "oAuthClients"},
	} {
		res := graphql.Do(graphql.Params{Schema: f.schema, RequestString: c.q, Context: context.Background()})
		if ids := ivIDsFromResult(res, c.key); len(ids) != 0 || len(res.Errors) != 0 {
			t.Errorf("%s with no caller: ids=%v errors=%v", c.key, ids, res.Errors)
		}
	}
	res := graphql.Do(graphql.Params{Schema: f.schema, Context: context.Background(),
		RequestString: `{ usersByID(id: "` + ivUSales + `") { id } }`})
	if m, _ := res.Data.(map[string]any); len(res.Errors) != 0 || m["usersByID"] != nil {
		t.Errorf("usersByID with no caller: %+v", res)
	}
}

// Step 4: a server-side identity (a plugin service account holding its grants
// in the root group, as plugin:<name> roles do) is a root reader like anyone
// else and is not narrowed; the paths that read through SQL or the
// DataSource directly (sign-in, findOrLink, SCIM, approval, minter, operator
// commands) never run these hooks.
func TestIdentityVisibility_RootHeldServerIdentityNotNarrowed(t *testing.T) {
	f := newIVFixture(t)
	for key, want := range map[string]int{"users": 7, "groups": 7, "memberships": 6, "signupRules": 2, "oAuthClients": 1, "apiKeys": 2} {
		res := ivRun(f, ivUPlugin, `{ `+key+` { id } }`)
		if got := len(ivIDsFromResult(res, key)); got != want {
			t.Errorf("plugin root reader %s: %d rows, want %d (errors %v)", key, got, want, res.Errors)
		}
	}
	// Reading the source directly is not narrowed by the hooks.
	rows, err := f.src.List(context.Background(), ivSchema(t).Tables["Users"], []string{"id"}, ListOptions{})
	if err != nil || len(rows) != 7 {
		t.Errorf("direct DataSource read: %d rows, err %v", len(rows), err)
	}
}
