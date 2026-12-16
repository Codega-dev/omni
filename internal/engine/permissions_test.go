package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// A grant written through the engine must take effect on the next request
// without a process restart. API-key users carry a constant permission
// version, so the version-keyed cache alone never invalidates for them —
// the after-write hooks on the permission tables have to do it. Regression
// test for exactly that (grants were invisible until restart).
func TestPermissionTableWriteInvalidatesCache(t *testing.T) {
	rules := []permissions.Rule{} // no grants yet: default deny
	eng := permissions.New(func(context.Context, permissions.Query) ([]permissions.Rule, error) {
		return rules, nil
	})
	h := NewHooks()
	RegisterPermissionHooks(h, eng, nil, nil, nil, ir.Schema{})

	target := ir.TableDef{Name: "TicketComments"}
	ctx := context.Background()

	if err := h.RunBeforeRead(ctx, target, "some-id"); err == nil {
		t.Fatal("expected deny before any grant exists")
	}

	rules = []permissions.Rule{{Effect: permissions.EffectAllow}}
	if err := h.RunBeforeRead(ctx, target, "some-id"); err == nil {
		t.Fatal("grant must not be visible yet — the empty rule set is cached")
	}

	// The grant lands as a RolePermissions insert; its after_create hook
	// must flush the cache so the next read sees the new rule.
	if err := h.RunAfterCreate(ctx, ir.TableDef{Name: "RolePermissions"}, map[string]any{}); err != nil {
		t.Fatalf("after_create on RolePermissions: %v", err)
	}
	if err := h.RunBeforeRead(ctx, target, "some-id"); err != nil {
		t.Errorf("read still denied after the grant was written: %v", err)
	}
}

// A plugin with a declared, approved read is allowed; without it, the call
// is denied under enforce and observed-but-allowed under record.
func TestPluginAuthorize_EnforceAndRecord(t *testing.T) {
	deny := permissions.New(func(context.Context, permissions.Query) ([]permissions.Rule, error) {
		return nil, nil // default deny: no grants
	})
	allow := permissions.New(func(context.Context, permissions.Query) ([]permissions.Rule, error) {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
	})
	pluginCtx := auth.WithUser(context.Background(), auth.User{ID: "plugin-git", Kind: "plugin"})
	target := ir.TableDef{Name: "Tickets"}

	// Approved manifest: the grant reaches the plugin like any human.
	h := NewHooks()
	RegisterPermissionHooks(h, allow, nil, nil, nil, ir.Schema{})
	if err := h.RunBeforeRead(pluginCtx, target, "x"); err != nil {
		t.Errorf("approved plugin read denied: %v", err)
	}

	// No grant, enforce: denied.
	h = NewHooks()
	RegisterPermissionHooks(h, deny, nil, nil, nil, ir.Schema{})
	SetPluginRecordMode(false)
	if err := h.RunBeforeRead(pluginCtx, target, "x"); err == nil {
		t.Error("ungranted plugin read allowed under enforce")
	}

	// No grant, record: observed and allowed.
	SetPluginRecordMode(true)
	defer SetPluginRecordMode(false)
	if err := h.RunBeforeRead(pluginCtx, target, "x"); err != nil {
		t.Errorf("ungranted plugin read denied under record: %v", err)
	}

	// Humans are unaffected by record mode.
	human := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	if err := h.RunBeforeRead(human, target, "x"); err == nil {
		t.Error("ungranted human read allowed under record mode")
	}
}

// Record mode covers a plugin's invoke grants too: before it did, a plugin
// with no approved manifest could read its tables under record but every
// call to another plugin's handler was refused (mci → search.query, 403).
func TestObservePluginDenial_InvokeUnderRecord(t *testing.T) {
	pluginCtx := auth.WithUser(context.Background(), auth.User{ID: "plugin-mci", Kind: "plugin"})
	human := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})

	SetPluginRecordMode(false)
	if ObservePluginDenial(pluginCtx, nil, "handler:search.query", "invoke") {
		t.Error("plugin invoke observed under enforce; it must be refused")
	}

	SetPluginRecordMode(true)
	defer SetPluginRecordMode(false)
	if !ObservePluginDenial(pluginCtx, nil, "handler:search.query", "invoke") {
		t.Error("plugin invoke refused under record; it must be observed and proceed")
	}
	if ObservePluginDenial(human, nil, "handler:search.query", "invoke") {
		t.Error("human invoke observed under record mode; record mode is for plugins only")
	}
	if ObservePluginDenial(context.Background(), nil, "handler:search.query", "invoke") {
		t.Error("anonymous invoke observed under record mode")
	}
}

func TestBoundCallerNestedRead(t *testing.T) {
	const dsl = `
table Groups {
  id uuid pk
}

table Tickets {
  id uuid pk
  group_id uuid ->Groups.id
  title text
  assignee_id uuid ->Users.id

  @scoped
}

table Users {
  id uuid pk
  name text
}
`
	s := parseSchema(t, dsl)
	src := &stubSource{rows: map[string][]map[string]any{
		"Tickets": {{"id": "t1", "group_id": "g1", "title": "Fix it", "assignee_id": "u1"}},
		"Users":   {{"id": "u1", "name": "SecretAssignee"}},
	}}
	h := NewHooks()
	eng := permissions.NewWithBound(func(context.Context, permissions.Query) ([]permissions.Rule, error) {
		return []permissions.Rule{{Effect: permissions.EffectAllow}}, nil
	}, func(context.Context) string { return "system.acme" })
	eng.SetBoundSafeResources([]string{"tickets"})
	RegisterPermissionHooks(h, eng, nil, nil, src, s)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, h)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human", GroupBound: "system.acme"})
	result := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ tickets { title assignee { name } } }`,
		Context:       ctx,
	})
	if len(result.Errors) == 0 {
		t.Fatal("nested read of Users should be denied for a bound caller")
	}
	deniedUsers := false
	for _, e := range result.Errors {
		msg := strings.ToLower(e.Message)
		if strings.Contains(msg, "users") && strings.Contains(msg, "not authorized") {
			deniedUsers = true
			if !strings.Contains(msg, "system.acme") {
				t.Errorf("denial message %q does not name the bound path", e.Message)
			}
		}
	}
	if !deniedUsers {
		t.Fatalf("errors = %v, want a permission denial for users", result.Errors)
	}
	data, _ := json.Marshal(result.Data)
	// The relation resolver must not hand back the user row it was denied.
	if strings.Contains(string(data), "SecretAssignee") || strings.Contains(string(data), `"name"`) {
		t.Errorf("denied nested user leaked into data: %s", data)
	}
}
