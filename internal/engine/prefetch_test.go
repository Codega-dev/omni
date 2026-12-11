package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"
)

const prefetchDSL = `
table Roles {
  id    uuid pk
  label text
}

table Persons {
  id      uuid pk
  name    text
  role_id uuid ->Roles.id
}
`

func newPrefetchSchema(t *testing.T) (graphql.Schema, *stubSource) {
	t.Helper()
	s := parseSchema(t, prefetchDSL)
	src := &stubSource{rows: map[string][]map[string]any{
		"Roles": {
			{"id": "r1", "label": "admin"},
			{"id": "r2", "label": "member"},
		},
		"Persons": {
			{"id": "p1", "name": "Ada", "role_id": "r1"},
			{"id": "p2", "name": "Grace", "role_id": "r2"},
			{"id": "p3", "name": "Linus", "role_id": "r1"},
		},
	}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema, src
}

// TestPrefetch_SingleRelationOneRoundTrip: three Person rows, the
// query selects role.label, the engine should hit Roles once via
// LookupByIDs (not three times via GetByID).
func TestPrefetch_SingleRelationOneRoundTrip(t *testing.T) {
	s, src := newPrefetchSchema(t)
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ persons { name role { label } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	for _, want := range []string{`"role":{"label":"admin"}`, `"role":{"label":"member"}`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %s in %s", want, data)
		}
	}
	// Round-trip count: one LookupByIDs, zero GetByID — N+1 regression
	// would show up as multiple GetByID calls.
	lookups := 0
	for _, entry := range src.log {
		if strings.HasPrefix(entry, "lookupByIDs Roles") {
			lookups++
		}
		if strings.HasPrefix(entry, "getByID") {
			t.Errorf("unexpected GetByID (N+1 regression): %s", entry)
		}
	}
	if lookups != 1 {
		t.Errorf("LookupByIDs calls = %d, want 1; log = %v", lookups, src.log)
	}
}

// TestPrefetch_NullFKResolvesNull is the regression guard for the typed-nil
// prefetch bug: a row whose nullable FK is null must resolve the relation to
// null — not to an empty related object whose non-null columns then fail with
// "cannot return null for non-nullable field". (This surfaced as the file
// explorer erroring on every root-level file, whose folder_id is null, when it
// selected folder { path }.)
func TestPrefetch_NullFKResolvesNull(t *testing.T) {
	const dsl = `
table Roles {
  id    uuid pk
  label text
}
table Persons {
  id      uuid pk
  name    text
  role_id uuid ? ->Roles.id
}
`
	s := parseSchema(t, dsl)
	src := &stubSource{rows: map[string][]map[string]any{
		"Roles": {{"id": "r1", "label": "admin"}},
		"Persons": {
			{"id": "p1", "name": "Ada", "role_id": "r1"},
			{"id": "p2", "name": "Eve", "role_id": nil}, // null FK — must resolve role: null
		},
	}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ persons { name role { label } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("unexpected errors (typed-nil prefetch regression): %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"role":null`) {
		t.Errorf("null-FK row should resolve role:null, got %s", data)
	}
	if !strings.Contains(string(data), `"label":"admin"`) {
		t.Errorf("non-null FK row should still resolve its relation, got %s", data)
	}
}

// TestPrefetch_NoRelationsSelectedSkipsLookup: the query selects no
// nested relation, the engine should NOT call LookupByIDs.
func TestPrefetch_NoRelationsSelectedSkipsLookup(t *testing.T) {
	s, src := newPrefetchSchema(t)
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ persons { name roleId } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	for _, entry := range src.log {
		if strings.HasPrefix(entry, "lookupByIDs") {
			t.Errorf("unexpected LookupByIDs when no relation selected: %s", entry)
		}
	}
}

// TestPrefetch_SingleRowPathFallsBackToGetByID: the byID path has no
// pre-fetch (only one row), so relation resolution must fall back to
// GetByID.
func TestPrefetch_SingleRowPathFallsBackToGetByID(t *testing.T) {
	s, _ := newPrefetchSchema(t)
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ personsByID(id: "p1") { name role { label } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"role":{"label":"admin"}`) {
		t.Errorf("got %s", data)
	}
}

// TestPrefetch_DistinctIDsDedup: two rows sharing the same FK value
// should result in one ID in the LookupByIDs call (not two).
func TestPrefetch_DistinctIDsDedup(t *testing.T) {
	s, src := newPrefetchSchema(t)
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ persons { role { label } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	for _, entry := range src.log {
		if entry == "lookupByIDs Roles len=2" {
			return // r1 and r2 only — p1 and p3 both have r1
		}
	}
	t.Errorf("expected single lookupByIDs with 2 dedup'd ids; log = %v", src.log)
}

// TestPrefetch_FragmentInlineWalked: a relation hidden inside an
// inline fragment is still detected by selectedRelations.
func TestPrefetch_FragmentInlineWalked(t *testing.T) {
	s, src := newPrefetchSchema(t)
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ persons { name ... on Persons { role { label } } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	found := false
	for _, entry := range src.log {
		if strings.HasPrefix(entry, "lookupByIDs Roles") {
			found = true
		}
	}
	if !found {
		t.Errorf("relation in inline fragment not pre-fetched; log = %v", src.log)
	}
}

func TestBuildSelectByIDs_SQL(t *testing.T) {
	s := parseSchema(t, prefetchDSL)
	tbl := s.Tables["Roles"]
	sql, args, err := BuildSelectByIDs(tbl, []string{"id", "label"}, []any{"r1", "r2"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, "id = ANY($1)") {
		t.Errorf("expected ANY in %s", sql)
	}
	if len(args) != 1 {
		t.Errorf("args = %v", args)
	}
}
