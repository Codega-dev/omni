package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
)

// TestHooks_NilSafe verifies every Run* method tolerates a nil
// receiver. The engine relies on this so resolver code paths don't
// branch on whether hooks were configured.
func TestHooks_NilSafe(t *testing.T) {
	var h *Hooks
	td := ir.TableDef{Name: "T"}
	cases := []struct {
		name string
		fn   func() error
	}{
		{"BeforeList", func() error { return h.RunBeforeList(context.Background(), td, &ListOptions{}) }},
		{"BeforeRead", func() error { return h.RunBeforeRead(context.Background(), td, "x") }},
		{"BeforeCreate", func() error { return h.RunBeforeCreate(context.Background(), td, map[string]any{}) }},
		{"BeforeUpdate", func() error { return h.RunBeforeUpdate(context.Background(), td, "x", map[string]any{}) }},
		{"BeforeDelete", func() error { return h.RunBeforeDelete(context.Background(), td, "x") }},
		{"BeforeSubscribe", func() error { return h.RunBeforeSubscribe(context.Background(), td) }},
		{"AfterRead", func() error { return h.RunAfterRead(context.Background(), td, map[string]any{}) }},
		{"AfterCreate", func() error { return h.RunAfterCreate(context.Background(), td, map[string]any{}) }},
		{"AfterUpdate", func() error { return h.RunAfterUpdate(context.Background(), td, map[string]any{}) }},
		{"AfterDelete", func() error { return h.RunAfterDelete(context.Background(), td, "x") }},
	}
	for _, c := range cases {
		if err := c.fn(); err != nil {
			t.Errorf("%s on nil Hooks returned %v, want nil", c.name, err)
		}
	}
}

// TestHooks_FiresInRegistrationOrder asserts wildcard hooks fire
// before table-specific hooks, and within each group, registration
// order is preserved.
func TestHooks_FiresInRegistrationOrder(t *testing.T) {
	h := NewHooks()
	var got []string
	mu := &sync.Mutex{}
	record := func(tag string) BeforeListHook {
		return func(ctx context.Context, _ ir.TableDef, _ *ListOptions) error {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, tag)
			return nil
		}
	}
	h.BeforeList("Persons", record("persons-1"))
	h.BeforeList(AllTables, record("wild-1"))
	h.BeforeList("Persons", record("persons-2"))
	h.BeforeList(AllTables, record("wild-2"))

	if err := h.RunBeforeList(context.Background(), ir.TableDef{Name: "Persons"}, &ListOptions{}); err != nil {
		t.Fatalf("RunBeforeList: %v", err)
	}
	want := []string{"wild-1", "wild-2", "persons-1", "persons-2"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

// TestHooks_TableScoping confirms a hook registered for table A does
// not fire when table B is queried, while wildcard hooks fire on both.
func TestHooks_TableScoping(t *testing.T) {
	h := NewHooks()
	var aHits, bHits, wildHits int
	h.BeforeList("A", func(context.Context, ir.TableDef, *ListOptions) error { aHits++; return nil })
	h.BeforeList("B", func(context.Context, ir.TableDef, *ListOptions) error { bHits++; return nil })
	h.BeforeList(AllTables, func(context.Context, ir.TableDef, *ListOptions) error { wildHits++; return nil })

	_ = h.RunBeforeList(context.Background(), ir.TableDef{Name: "A"}, &ListOptions{})
	_ = h.RunBeforeList(context.Background(), ir.TableDef{Name: "B"}, &ListOptions{})

	if aHits != 1 || bHits != 1 || wildHits != 2 {
		t.Errorf("hits: A=%d B=%d wild=%d, want 1/1/2", aHits, bHits, wildHits)
	}
}

// TestHooks_ErrorShortCircuits verifies the first non-nil error stops
// the chain — later hooks must not fire.
func TestHooks_ErrorShortCircuits(t *testing.T) {
	h := NewHooks()
	var laterFired bool
	denyErr := errors.New("denied")
	h.BeforeCreate("T", func(context.Context, ir.TableDef, map[string]any) error { return denyErr })
	h.BeforeCreate("T", func(context.Context, ir.TableDef, map[string]any) error { laterFired = true; return nil })

	err := h.RunBeforeCreate(context.Background(), ir.TableDef{Name: "T"}, map[string]any{})
	if !errors.Is(err, denyErr) {
		t.Errorf("err = %v, want denyErr", err)
	}
	if laterFired {
		t.Errorf("later hook should not fire after short-circuit")
	}
}

// TestHooks_MutatesPayload exercises the contract that before-hooks
// can shape the request. A before_create hook injecting a field must
// be visible to the DataSource.
func TestHooks_MutatesPayload(t *testing.T) {
	s := parseSchema(t, `
table Persons {
  id   uuid pk
  name text
  age  int ?
}
`)
	src := &stubSource{rows: map[string][]map[string]any{"Persons": {}}}
	hooks := NewHooks()
	hooks.BeforeCreate("Persons", func(_ context.Context, _ ir.TableDef, input map[string]any) error {
		input["age"] = 99
		return nil
	})
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	result := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createPersons(input: { name: "Ada" }) { name age } }`,
		Context:       context.Background(),
	})
	if len(result.Errors) > 0 {
		t.Fatalf("errors: %v", result.Errors)
	}
	out, _ := json.Marshal(result.Data)
	if string(out) != `{"createPersons":{"age":99,"name":"Ada"}}` {
		t.Errorf("data = %s, want createPersons.age = 99 (hook-injected)", out)
	}
}

// TestHooks_BeforeAndAfterFire confirms both phases run on a single
// query, in the right order.
func TestHooks_BeforeAndAfterFire(t *testing.T) {
	s := parseSchema(t, `
table Persons {
  id uuid pk
  name text
}
`)
	src := &stubSource{rows: map[string][]map[string]any{
		"Persons": {{"id": "p1", "name": "Ada"}},
	}}
	hooks := NewHooks()
	var trail []string
	hooks.BeforeList("Persons", func(context.Context, ir.TableDef, *ListOptions) error {
		trail = append(trail, "before_list")
		return nil
	})
	hooks.AfterRead("Persons", func(context.Context, ir.TableDef, map[string]any) error {
		trail = append(trail, "after_read")
		return nil
	})
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ persons { name } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	want := []string{"before_list", "after_read"}
	if fmt.Sprint(trail) != fmt.Sprint(want) {
		t.Errorf("trail = %v, want %v", trail, want)
	}
}

// TestHooks_BeforeDeniesAbortsResolver ensures a before-hook error is
// surfaced as a GraphQL error and the DataSource is not touched.
func TestHooks_BeforeDeniesAbortsResolver(t *testing.T) {
	s := parseSchema(t, `
table Persons {
  id uuid pk
  name text
}
`)
	src := &stubSource{rows: map[string][]map[string]any{
		"Persons": {{"id": "p1", "name": "Ada"}},
	}}
	hooks := NewHooks()
	hooks.BeforeList(AllTables, func(context.Context, ir.TableDef, *ListOptions) error {
		return errors.New("hook denied")
	})
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ persons { name } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 || !strings.Contains(res.Errors[0].Message, "hook denied") {
		t.Errorf("expected hook denied error, got %v", res.Errors)
	}
	if len(src.log) != 0 {
		t.Errorf("DataSource should not have been hit, log = %v", src.log)
	}
}
