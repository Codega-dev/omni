package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
)

const inverseFixtureDSL = `
table Authors {
  id uuid pk
  name text
}

table Books {
  id uuid pk
  author_id uuid ->Authors.id inverse(books)
  title text
  seq int
}

table Chapters {
  id uuid pk
  book_id uuid ->Books.id inverse(chapters)
  title text
  seq int
}
`

func newInverseSchema(t *testing.T, rows map[string][]map[string]any) (graphql.Schema, *stubSource) {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(inverseFixtureDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: rows}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema, src
}

func inverseRows() map[string][]map[string]any {
	return map[string][]map[string]any{
		"Authors": {
			{"id": "a1", "name": "A1"},
			{"id": "a2", "name": "A2"},
			{"id": "a3", "name": "A3"},
		},
		"Books": {
			{"id": "b1", "author_id": "a1", "title": "x", "seq": 1},
			{"id": "b2", "author_id": "a1", "title": "y", "seq": 2},
			{"id": "b3", "author_id": "a2", "title": "x", "seq": 3},
		},
		"Chapters": {
			{"id": "c1", "book_id": "b1", "title": "c", "seq": 1},
			{"id": "c2", "book_id": "b1", "title": "d", "seq": 2},
			{"id": "c3", "book_id": "b2", "title": "e", "seq": 3},
		},
	}
}

func countLogPrefix(log []string, prefix string) int {
	n := 0
	for _, e := range log {
		if strings.HasPrefix(e, prefix) {
			n++
		}
	}
	return n
}

// Two-level nested query over several parents costs one statement per
// selected relation per level.
func TestInverse_TwoLevelStatementCount(t *testing.T) {
	schema, src := newInverseSchema(t, inverseRows())
	res := graphql.Do(graphql.Params{
		Schema:        schema,
		RequestString: `{ authors { id books { id chapters { id } } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	if got := countLogPrefix(src.log, "list Authors"); got != 1 {
		t.Errorf("list Authors = %d, want 1; log=%v", got, src.log)
	}
	if got := countLogPrefix(src.log, "list Books"); got != 1 {
		t.Errorf("list Books = %d, want 1; log=%v", got, src.log)
	}
	if got := countLogPrefix(src.log, "list Chapters"); got != 1 {
		t.Errorf("list Chapters = %d, want 1; log=%v", got, src.log)
	}
	for _, e := range src.log {
		if strings.HasPrefix(e, "getByID") || strings.HasPrefix(e, "lookupByIDs") {
			t.Errorf("unexpected single-row fetch %q; log=%v", e, src.log)
		}
	}
	data, _ := json.Marshal(res.Data)
	for _, want := range []string{`"books":`, `"chapters":`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %s in %s", want, data)
		}
	}
}

// A parent with zero children gets an empty list, never null.
func TestInverse_ZeroChildrenEmptyList(t *testing.T) {
	schema, _ := newInverseSchema(t, inverseRows())
	res := graphql.Do(graphql.Params{
		Schema:        schema,
		RequestString: `{ authors { id books { id } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	// a3 has no books.
	if !strings.Contains(string(data), `"id":"a3"`) {
		t.Fatalf("missing a3 in %s", data)
	}
	// Find a3's books entry: it must be [] not null. The JSON for a3's
	// row contains "books":[].
	if strings.Contains(string(data), `"id":"a3","books":null`) || strings.Contains(string(data), `"books":null`) && strings.Contains(string(data), `"id":"a3"`) {
		t.Errorf("a3 books is null, want []; %s", data)
	}
	var parsed struct {
		Authors []struct {
			ID    string `json:"id"`
			Books []any  `json:"books"`
		} `json:"authors"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, a := range parsed.Authors {
		if a.ID == "a3" && a.Books == nil {
			t.Errorf("a3 books is nil, want empty list")
		}
	}
}

// Per-parent limit without orderBy uses primary-key order.
func TestInverse_PerParentLimitPKOrder(t *testing.T) {
	rows := map[string][]map[string]any{
		"Authors": {{"id": "a1"}, {"id": "a2"}, {"id": "a3"}},
		"Books": {
			{"id": "b5", "author_id": "a1"},
			{"id": "b4", "author_id": "a1"},
			{"id": "b3", "author_id": "a1"},
			{"id": "b2", "author_id": "a1"},
			{"id": "b1", "author_id": "a1"},
			{"id": "c1", "author_id": "a2"},
		},
		"Chapters": {},
	}
	schema, _ := newInverseSchema(t, rows)
	res := graphql.Do(graphql.Params{
		Schema:        schema,
		RequestString: `{ authors { id books(limit: 2) { id } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	var parsed struct {
		Authors []struct {
			ID    string `json:"id"`
			Books []struct {
				ID string `json:"id"`
			} `json:"books"`
		} `json:"authors"`
	}
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	got := map[string]int{}
	for _, a := range parsed.Authors {
		got[a.ID] = len(a.Books)
	}
	if got["a1"] != 2 || got["a2"] != 1 || got["a3"] != 0 {
		t.Fatalf("counts = %v, want a1=2 a2=1 a3=0", got)
	}
	// PK order: b1, b2 for a1.
	for _, a := range parsed.Authors {
		if a.ID == "a1" {
			if len(a.Books) != 2 || a.Books[0].ID != "b1" || a.Books[1].ID != "b2" {
				t.Errorf("a1 books = %+v, want [b1 b2]", a.Books)
			}
		}
	}
}

// Per-parent limit with orderBy respects the ordering per parent.
func TestInverse_PerParentLimitWithOrderBy(t *testing.T) {
	rows := map[string][]map[string]any{
		"Authors": {{"id": "a1"}},
		"Books": {
			{"id": "b1", "author_id": "a1", "seq": 1},
			{"id": "b2", "author_id": "a1", "seq": 5},
			{"id": "b3", "author_id": "a1", "seq": 3},
		},
		"Chapters": {},
	}
	schema, _ := newInverseSchema(t, rows)
	res := graphql.Do(graphql.Params{
		Schema:        schema,
		RequestString: `{ authors { books(orderBy: [{field: SEQ, direction: DESC}], limit: 2) { id seq } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"seq":5`) || !strings.Contains(string(data), `"seq":3`) {
		t.Errorf("want seq 5,3 in %s", data)
	}
	if strings.Contains(string(data), `"seq":1`) {
		t.Errorf("seq 1 should be cut by per-parent limit in %s", data)
	}
}

// Filter on the nested field applies before batching.
func TestInverse_Filter(t *testing.T) {
	schema, _ := newInverseSchema(t, inverseRows())
	res := graphql.Do(graphql.Params{
		Schema:        schema,
		RequestString: `{ authors { id books(filter: {title: {_eq: "x"}}) { id title } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if strings.Contains(string(data), `"title":"y"`) {
		t.Errorf("filter did not apply in %s", data)
	}
	if !strings.Contains(string(data), `"title":"x"`) {
		t.Errorf("missing filtered rows in %s", data)
	}
}

// Two aliases with different arguments return their own results.
func TestInverse_TwoAliases(t *testing.T) {
	schema, src := newInverseSchema(t, inverseRows())
	res := graphql.Do(graphql.Params{
		Schema:        schema,
		RequestString: `{ authors { id a: books(limit: 1) { id } b: books(filter: {title: {_eq: "y"}}) { id title } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"a":`) || !strings.Contains(string(data), `"b":`) {
		t.Fatalf("aliases missing in %s", data)
	}
	if got := countLogPrefix(src.log, "list Books"); got != 2 {
		t.Errorf("list Books = %d, want 2 (one per alias); log=%v", got, src.log)
	}
}

// ByID parents resolve through one statement.
func TestInverse_ByIDPath(t *testing.T) {
	schema, src := newInverseSchema(t, inverseRows())
	res := graphql.Do(graphql.Params{
		Schema:        schema,
		RequestString: `{ authorsByID(id: "a1") { id books { id } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"books":[`) {
		t.Errorf("missing books in %s", data)
	}
	if got := countLogPrefix(src.log, "list Books"); got != 1 {
		t.Errorf("list Books = %d, want 1; log=%v", got, src.log)
	}
}

// A foreign key to Tickets.id exposes the field on every typed kind.
func TestInverse_TicketKind(t *testing.T) {
	const dsl = `
table Tickets {
  id uuid pk
  title text
  kind text
}
ticket Bugs {
  severity text
}
table Runs {
  id uuid pk
  ticket_id uuid ->Tickets.id inverse(runs)
  outcome text
}
`
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{
		"Tickets": {{"id": "t1", "title": "anchor", "kind": "bugs"}},
		"Bugs":    {{"id": "t1", "title": "anchor", "kind": "bugs", "severity": "high"}},
		"Runs":    {{"id": "r1", "ticket_id": "t1", "outcome": "ok"}},
	}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for _, q := range []string{
		`{ tickets { id runs { outcome } } }`,
		`{ bugs { id severity runs { outcome } } }`,
		`{ bugsByID(id: "t1") { runs { outcome } } }`,
	} {
		res := graphql.Do(graphql.Params{Schema: gqlSchema, RequestString: q, Context: context.Background()})
		if len(res.Errors) > 0 {
			t.Fatalf("%s errors: %v", q, res.Errors)
		}
		data, _ := json.Marshal(res.Data)
		if !strings.Contains(string(data), `"outcome":"ok"`) {
			t.Errorf("%s missing runs in %s", q, data)
		}
	}
}

// Self-reference exposes children on the same type.
func TestInverse_SelfReference(t *testing.T) {
	const dsl = `
table Nodes {
  id uuid pk
  parent_id uuid ? ->Nodes.id inverse(children)
  name text
}
`
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{
		"Nodes": {
			{"id": "n1", "parent_id": nil, "name": "root"},
			{"id": "n2", "parent_id": "n1", "name": "leaf"},
		},
	}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ nodes { id children { id name } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"name":"leaf"`) {
		t.Errorf("missing leaf in %s", data)
	}
}

// Scoped children are scoped as the child's own list.
func TestInverse_ScopedChild(t *testing.T) {
	const dsl = `
table Groups {
  id uuid pk
}
table Projects {
  id uuid pk
  name text
}
table Tasks {
  id uuid pk
  group_id uuid ->Groups.id
  project_id uuid ->Projects.id inverse(tasks)
  title text
  @scoped
}
`
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{
		"Projects": {{"id": "p1", "name": "proj"}},
		"Tasks": {
			{"id": "t1", "group_id": "g1", "project_id": "p1", "title": "in"},
			{"id": "t2", "group_id": "g2", "project_id": "p1", "title": "out"},
		},
	}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterScopedHooks(s, hooks, staticGroups("g1"))
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ projects { id tasks { id title } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"title":"in"`) {
		t.Errorf("missing in-scope task in %s", data)
	}
	if strings.Contains(string(data), `"title":"out"`) {
		t.Errorf("out-of-scope task leaked in %s", data)
	}
}

// Personal children are scoped as the child's own list.
func TestInverse_PersonalChild(t *testing.T) {
	const dsl = `
table Users {
  id uuid pk
}
table Projects {
  id uuid pk
  name text
}
table Notes {
  id uuid pk
  recipient_id uuid ->Users.id
  project_id uuid ->Projects.id inverse(notes)
  body text
  @personal(recipient_id)
}
`
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{
		"Projects": {{"id": "p1", "name": "proj"}},
		"Notes": {
			{"id": "n1", "recipient_id": "u1", "project_id": "p1", "body": "mine"},
			{"id": "n2", "recipient_id": "u2", "project_id": "p1", "body": "theirs"},
		},
	}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterPersonalHooks(s, hooks, src)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ projects { id notes { id body } } }`,
		Context:       ctx,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"body":"mine"`) {
		t.Errorf("missing own note in %s", data)
	}
	if strings.Contains(string(data), `"body":"theirs"`) {
		t.Errorf("other user's note leaked in %s", data)
	}
}

// A RunBeforeList refusal fails the field the way it fails the top list.
func TestInverse_BeforeListRefusalFailsField(t *testing.T) {
	schema, _ := newInverseSchema(t, inverseRows())
	// Rebuild with a refusing hook on Books.
	s, err := parser.Parse("t.dsl", []byte(inverseFixtureDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: inverseRows()}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	hooks.BeforeList("Books", func(_ context.Context, _ ir.TableDef, _ *ListOptions) error {
		return fmt.Errorf("no books for you")
	})
	_ = schema
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ authors { id books { id } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected field error, got none")
	}
	if !strings.Contains(fmt.Sprint(res.Errors), "no books for you") {
		t.Errorf("errors = %v, want refusal", res.Errors)
	}
}

// Depth beyond 3 is refused naming the limit, with no SQL run.
func TestInverse_DepthRefusedWithoutSQL(t *testing.T) {
	const dsl = `
table Nodes {
  id uuid pk
  parent_id uuid ? ->Nodes.id inverse(children)
  name text
}
`
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{
		"Nodes": {{"id": "n1", "parent_id": nil, "name": "root"}},
	}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ nodes { id children { id children { id children { id children { id } } } } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected depth error, got none")
	}
	msg := fmt.Sprint(res.Errors)
	if !strings.Contains(msg, "limit") || !strings.Contains(msg, "3") {
		t.Errorf("error %v does not name the limit", res.Errors)
	}
	if len(src.log) != 0 {
		t.Errorf("expected no SQL, log = %v", src.log)
	}
	// Three deep is allowed.
	res2 := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ nodes { id children { id children { id children { id } } } } }`,
		Context:       context.Background(),
	})
	if len(res2.Errors) > 0 {
		t.Errorf("depth 3 should pass, got %v", res2.Errors)
	}
}
