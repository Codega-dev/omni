package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"
)

const predicatesDSL = `
table Persons {
  id   uuid pk
  name text
  age  int ?
}
`

func newPredicatesSchema(t *testing.T, rows []map[string]any) graphql.Schema {
	t.Helper()
	s := parseSchema(t, predicatesDSL)
	src := &stubSource{rows: map[string][]map[string]any{"Persons": rows}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema
}

func runQuery(t *testing.T, schema graphql.Schema, q string) string {
	t.Helper()
	res := graphql.Do(graphql.Params{Schema: schema, RequestString: q, Context: context.Background()})
	if len(res.Errors) > 0 {
		t.Fatalf("query errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	return string(data)
}

func TestPredicate_Eq(t *testing.T) {
	rows := []map[string]any{
		{"id": "p1", "name": "Ada", "age": 36},
		{"id": "p2", "name": "Grace", "age": 85},
	}
	s := newPredicatesSchema(t, rows)
	got := runQuery(t, s, `{ persons(filter: { name: { _eq: "Ada" } }) { name } }`)
	if got != `{"persons":[{"name":"Ada"}]}` {
		t.Errorf("got %s", got)
	}
}

func TestPredicate_In(t *testing.T) {
	rows := []map[string]any{
		{"id": "p1", "name": "Ada", "age": 36},
		{"id": "p2", "name": "Grace", "age": 85},
		{"id": "p3", "name": "Linus", "age": 50},
	}
	s := newPredicatesSchema(t, rows)
	got := runQuery(t, s, `{ persons(filter: { name: { _in: ["Ada", "Linus"] } }) { name } }`)
	if !strings.Contains(got, `Ada`) || !strings.Contains(got, `Linus`) || strings.Contains(got, `Grace`) {
		t.Errorf("got %s", got)
	}
}

func TestPredicate_Gt(t *testing.T) {
	rows := []map[string]any{
		{"id": "p1", "name": "Ada", "age": 36},
		{"id": "p2", "name": "Grace", "age": 85},
		{"id": "p3", "name": "Young", "age": 20},
	}
	s := newPredicatesSchema(t, rows)
	got := runQuery(t, s, `{ persons(filter: { age: { _gt: 30 } }) { name } }`)
	if !strings.Contains(got, "Ada") || !strings.Contains(got, "Grace") || strings.Contains(got, "Young") {
		t.Errorf("got %s", got)
	}
}

func TestPredicate_IsNull(t *testing.T) {
	rows := []map[string]any{
		{"id": "p1", "name": "Ada", "age": 36},
		{"id": "p2", "name": "Mystery", "age": nil},
	}
	s := newPredicatesSchema(t, rows)
	got := runQuery(t, s, `{ persons(filter: { age: { _is_null: true } }) { name } }`)
	if !strings.Contains(got, "Mystery") || strings.Contains(got, "Ada") {
		t.Errorf("_is_null = true: %s", got)
	}
	got = runQuery(t, s, `{ persons(filter: { age: { _is_null: false } }) { name } }`)
	if !strings.Contains(got, "Ada") || strings.Contains(got, "Mystery") {
		t.Errorf("_is_null = false: %s", got)
	}
}

func TestPredicate_AndCombinator(t *testing.T) {
	rows := []map[string]any{
		{"id": "p1", "name": "Ada", "age": 36},
		{"id": "p2", "name": "Ada", "age": 12},
	}
	s := newPredicatesSchema(t, rows)
	got := runQuery(t, s, `{ persons(filter: { _and: [
		{ name: { _eq: "Ada" } },
		{ age: { _gte: 18 } }
	] }) { name age } }`)
	if got != `{"persons":[{"age":36,"name":"Ada"}]}` {
		t.Errorf("got %s", got)
	}
}

func TestPredicate_OrCombinator(t *testing.T) {
	rows := []map[string]any{
		{"id": "p1", "name": "Ada", "age": 36},
		{"id": "p2", "name": "Grace", "age": 85},
		{"id": "p3", "name": "Mystery", "age": 12},
	}
	s := newPredicatesSchema(t, rows)
	got := runQuery(t, s, `{ persons(filter: { _or: [
		{ name: { _eq: "Ada" } },
		{ name: { _eq: "Grace" } }
	] }) { name } }`)
	if !strings.Contains(got, "Ada") || !strings.Contains(got, "Grace") || strings.Contains(got, "Mystery") {
		t.Errorf("got %s", got)
	}
}

func TestPredicate_NotCombinator(t *testing.T) {
	rows := []map[string]any{
		{"id": "p1", "name": "Ada"},
		{"id": "p2", "name": "Grace"},
	}
	s := newPredicatesSchema(t, rows)
	got := runQuery(t, s, `{ persons(filter: { _not: { name: { _eq: "Ada" } } }) { name } }`)
	if !strings.Contains(got, "Grace") || strings.Contains(got, "Ada") {
		t.Errorf("got %s", got)
	}
}

// TestBuildSelect_PredicateSQL is a unit test directly against the SQL
// builder, so the per-operator placeholder discipline is locked in.
func TestBuildSelect_PredicateSQL(t *testing.T) {
	s := parseSchema(t, predicatesDSL)
	tbl := s.Tables["Persons"]
	pred := &Predicate{Op: OpAnd, Sub: []Predicate{
		{Op: OpEq, Column: "name", Value: "Ada"},
		{Op: OpGt, Column: "age", Value: 18},
	}}
	sql, args := BuildSelect(tbl, []string{"id"}, ListOptions{Predicate: pred})
	if !strings.Contains(sql, "name = $1") {
		t.Errorf("missing name predicate: %s", sql)
	}
	if !strings.Contains(sql, "age > $2") {
		t.Errorf("missing age predicate: %s", sql)
	}
	if len(args) != 2 || args[0] != "Ada" || args[1] != 18 {
		t.Errorf("args = %v", args)
	}
}

func TestBuildSelect_InEmitsANY(t *testing.T) {
	s := parseSchema(t, predicatesDSL)
	tbl := s.Tables["Persons"]
	pred := &Predicate{Op: OpIn, Column: "name", Value: []any{"Ada", "Grace"}}
	sql, args := BuildSelect(tbl, []string{"id"}, ListOptions{Predicate: pred})
	if !strings.Contains(sql, "name = ANY($1)") {
		t.Errorf("expected ANY, got %s", sql)
	}
	if len(args) != 1 {
		t.Errorf("args = %v", args)
	}
}

// TestBuildSelect_LtreeFilterOps covers the new _descendant_of /
// _ancestor_of / _match operators that nest inside the filter input.
// They emit the same `<@` / `@>` / `~` SQL the legacy PathFilter
// shortcut does, but as native Predicate nodes — so they compose with
// _and / _or / _not.
func TestBuildSelect_LtreeFilterOps(t *testing.T) {
	const dsl = `
table Tickets {
  id   uuid pk
  path ltree
}
`
	tbl := table(t, dsl, "Tickets")
	cases := []struct {
		name string
		pred Predicate
		want string
	}{
		{"descendant_of", Predicate{Op: OpDescendantOf, Column: "path", Value: "campaign.spring"},
			"path <@ $1::ltree"},
		{"ancestor_of", Predicate{Op: OpAncestorOf, Column: "path", Value: "campaign.spring.us"},
			"path @> $1::ltree"},
		{"match", Predicate{Op: OpLtreeMatch, Column: "path", Value: "campaign.*.product.*"},
			"path ~ $1::lquery"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sql, args := BuildSelect(tbl, []string{"id"}, ListOptions{Predicate: &tc.pred})
			if !strings.Contains(sql, tc.want) {
				t.Errorf("sql = %q, want substring %q", sql, tc.want)
			}
			if len(args) != 1 || args[0] != tc.pred.Value {
				t.Errorf("args = %v, want [%v]", args, tc.pred.Value)
			}
		})
	}
}
