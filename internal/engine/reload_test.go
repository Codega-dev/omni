package engine

import (
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
)

// hasQueryField reports whether the engine's currently-served schema exposes a
// top-level query field. QueryType has a pointer receiver, so the schema must
// be bound to a local before the call.
func hasQueryField(t *testing.T, eng *Engine, name string) bool {
	t.Helper()
	sc := eng.Schema()
	_, ok := sc.QueryType().Fields()[name]
	return ok
}

// TestEngineReloadSwapsSchema is the hot-reload contract: Reload rebuilds the
// schema from a new IR and the live engine serves it — the old tables are gone
// and the new ones are queryable, with no new Engine and no restart.
func TestEngineReloadSwapsSchema(t *testing.T) {
	before := parseSchema(t, `
table Alphas {
  id   uuid pk
  name text
}
`)
	eng, err := New(Config{IR: before})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if !hasQueryField(t, eng, "alphas") {
		t.Fatalf("initial schema is missing the alphas query field")
	}
	if hasQueryField(t, eng, "betas") {
		t.Fatalf("initial schema unexpectedly has the betas query field")
	}

	after := parseSchema(t, `
table Betas {
  id    uuid pk
  label text
}
`)
	if err := eng.Reload(after); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !hasQueryField(t, eng, "betas") {
		t.Fatalf("reloaded schema is missing the betas query field")
	}
	if hasQueryField(t, eng, "alphas") {
		t.Fatalf("reloaded schema still exposes the dropped alphas query field")
	}
}

// TestEngineReloadBuildBeforeSwap proves a Reload whose new IR fails to build
// leaves the live schema untouched — the engine keeps serving the old one.
func TestEngineReloadBuildBeforeSwap(t *testing.T) {
	good := parseSchema(t, `
table Alphas {
  id   uuid pk
  name text
}
`)
	eng, err := New(Config{IR: good})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// An empty IR has no query fields, which graphql-go rejects ("Query must
	// define one or more fields") — a stand-in for any IR that fails schema
	// assembly. Reload must surface the error and not swap.
	if err := eng.Reload(ir.Schema{}); err == nil {
		t.Fatal("Reload accepted an IR that should fail to build")
	}
	if !hasQueryField(t, eng, "alphas") {
		t.Fatalf("a failed Reload corrupted the live schema — alphas is gone")
	}
}

func TestExtraMutationsMerged(t *testing.T) {
	irSchema := parseSchema(t, `
table Groups {
  id uuid pk
  name text
}
`)
	eng, err := New(Config{
		IR: irSchema,
		ExtraMutations: graphql.Fields{
			"extraPing": &graphql.Field{
				Type: graphql.String,
				Resolve: func(graphql.ResolveParams) (any, error) {
					return "pong", nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	hasMutationField := func(name string) bool {
		sc := eng.Schema()
		_, ok := sc.MutationType().Fields()[name]
		return ok
	}

	if !hasMutationField("extraPing") {
		t.Fatalf("initial schema is missing the extraPing mutation field")
	}
	if !hasMutationField("createGroups") {
		t.Fatalf("initial schema is missing the generated createGroups mutation field")
	}

	res := graphql.Do(graphql.Params{
		Schema:        eng.Schema(),
		Context:       operatorCtx(),
		RequestString: `mutation { extraPing }`,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("extra mutation: %v", res.Errors)
	}
	data, _ := res.Data.(map[string]any)
	if data["extraPing"] != "pong" {
		t.Fatalf("extraPing returned %v, want pong; data=%+v", data["extraPing"], res.Data)
	}

	if err := eng.Reload(irSchema); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !hasMutationField("extraPing") {
		t.Fatalf("reloaded schema is missing the extraPing mutation field")
	}

	_, err = New(Config{
		IR: irSchema,
		ExtraMutations: graphql.Fields{
			"createGroups": &graphql.Field{Type: graphql.String},
		},
	})
	if err == nil {
		t.Fatal("New accepted an extra mutation colliding with generated createGroups")
	}
	if !strings.Contains(err.Error(), "createGroups") {
		t.Fatalf("collision error %q does not name createGroups", err.Error())
	}
}
