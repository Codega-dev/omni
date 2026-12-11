package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/auth"
)

// stampedDSL is a @scoped table with non-null server-stamped columns
// (owner_user_id, group_id) and a plain required column (title).
const stampedDSL = `
table Users {
  id uuid pk default(gen_random_uuid())
  email text unique
}

table Groups {
  id uuid pk default(gen_random_uuid())
  name text
}

table Projects {
  id uuid pk default(gen_random_uuid())
  group_id uuid ->Groups.id
  owner_user_id uuid ->Users.id
  title text
  @scoped
}
`

// stampedTicketDSL is a Tickets anchor declared like
// schema/core-tickets.dsl (scoped, owner, title) plus one typed kind.
const stampedTicketDSL = `
table Users {
  id uuid pk default(gen_random_uuid())
  email text unique
}

table Groups {
  id uuid pk default(gen_random_uuid())
  name text
}

table Tickets {
  id uuid pk default(gen_random_uuid())
  group_id uuid ->Groups.id filter
  kind text filter sort default('ticket')
  path ltree filter sort
  parent_id uuid ? ->Tickets.id filter
  title text filter sort
  state_id uuid ? filter
  owner_user_id uuid ->Users.id filter
  assignee_id uuid ? ->Users.id filter
  @scoped
}

ticket Designs {
  name text filter
}
`

func isNonNull(t *testing.T, typ graphql.Output) bool {
	t.Helper()
	_, ok := typ.(*graphql.NonNull)
	return ok
}

func createInputOf(t *testing.T, schema graphql.Schema, typeName string) *graphql.InputObject {
	t.Helper()
	typ, ok := schema.Type(typeName).(*graphql.InputObject)
	if !ok {
		t.Fatalf("%s is not an input object", typeName)
	}
	return typ
}

// TestCreateInput_ServerStampedOptional pins the input shape: stamped
// columns stay writable but optional, everything else keeps its
// NonNull wrapper, and update inputs are all optional.
func TestCreateInput_ServerStampedOptional(t *testing.T) {
	s := parseSchema(t, stampedDSL)
	src := &stubSource{rows: map[string][]map[string]any{}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	in := createInputOf(t, gqlSchema, "ProjectsCreateInput")
	for _, want := range []string{"groupId", "ownerUserId", "title"} {
		if _, has := in.Fields()[want]; !has {
			t.Fatalf("ProjectsCreateInput missing %q", want)
		}
	}
	if isNonNull(t, in.Fields()["groupId"].Type) {
		t.Errorf("groupId should be optional (server stamps it), got NonNull")
	}
	if isNonNull(t, in.Fields()["ownerUserId"].Type) {
		t.Errorf("ownerUserId should be optional (server stamps it), got NonNull")
	}
	if !isNonNull(t, in.Fields()["title"].Type) {
		t.Errorf("title should stay NonNull, got optional")
	}
	up := createInputOf(t, gqlSchema, "ProjectsUpdateInput")
	for _, name := range []string{"groupId", "ownerUserId", "title"} {
		if isNonNull(t, up.Fields()[name].Type) {
			t.Errorf("ProjectsUpdateInput.%s should be optional, got NonNull", name)
		}
	}
}

// TestCreateInput_TypedKindStampedOptional is the same shape through a
// flattened ticket kind: the kind's create input carries the anchor's
// stamped columns as optional and the kind's own required columns as
// required.
func TestCreateInput_TypedKindStampedOptional(t *testing.T) {
	s := parseSchema(t, stampedTicketDSL)
	src := &stubSource{rows: map[string][]map[string]any{}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	in := createInputOf(t, gqlSchema, "DesignsCreateInput")
	for _, want := range []string{"groupId", "ownerUserId", "title", "name"} {
		if _, has := in.Fields()[want]; !has {
			t.Fatalf("DesignsCreateInput missing %q", want)
		}
	}
	if isNonNull(t, in.Fields()["groupId"].Type) {
		t.Errorf("groupId should be optional (server stamps it), got NonNull")
	}
	if isNonNull(t, in.Fields()["ownerUserId"].Type) {
		t.Errorf("ownerUserId should be optional (server stamps it), got NonNull")
	}
	if !isNonNull(t, in.Fields()["title"].Type) {
		t.Errorf("title should stay NonNull, got optional")
	}
	if !isNonNull(t, in.Fields()["name"].Type) {
		t.Errorf("name should stay NonNull, got optional")
	}
	up := createInputOf(t, gqlSchema, "DesignsUpdateInput")
	for _, name := range []string{"groupId", "ownerUserId", "title", "name"} {
		if _, has := up.Fields()[name]; !has {
			continue
		}
		if isNonNull(t, up.Fields()[name].Type) {
			t.Errorf("DesignsUpdateInput.%s should be optional, got NonNull", name)
		}
	}
}

// ticketViewStub merges anchor + extension rows for a flattened kind's
// view read. The stub DataSource stores them separately (Tickets and
// Designs); the typed create reads back through the Designs view, so a
// plain stub lookup would miss half the columns.
type ticketViewStub struct {
	*stubSource
	flat string
}

func (s *ticketViewStub) GetByID(ctx context.Context, t ir.TableDef, cols []string, id any) (map[string]any, error) {
	if t.Name != s.flat {
		return s.stubSource.GetByID(ctx, t, cols, id)
	}
	var anchor, ext map[string]any
	for _, r := range s.rows["Tickets"] {
		if fmt.Sprint(r["id"]) == fmt.Sprint(id) {
			anchor = r
			break
		}
	}
	for _, r := range s.rows[s.flat] {
		if fmt.Sprint(r["id"]) == fmt.Sprint(id) {
			ext = r
			break
		}
	}
	if anchor == nil && ext == nil {
		return nil, nil
	}
	merged := map[string]any{}
	for k, v := range anchor {
		merged[k] = v
	}
	for k, v := range ext {
		merged[k] = v
	}
	return stubWithCols(merged, cols), nil
}

// TestCreateInput_StampedCreateStampsOwner: a typed ticket create that
// sends no ownerUserId succeeds and the stored anchor row's owner is
// the caller.
func TestCreateInput_StampedCreateStampsOwner(t *testing.T) {
	s := parseSchema(t, stampedTicketDSL)
	expanded, _, err := ExpandTicketKinds(s)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	inner := &stubSource{rows: map[string][]map[string]any{}}
	src := &ticketViewStub{stubSource: inner, flat: "Designs"}
	hooks := NewHooks()
	RegisterBuiltinHooks(expanded, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	ctx := auth.WithUser(context.Background(), auth.User{ID: "caller-1", Kind: "human"})
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createDesigns(input: {title: "x", name: "x", groupId: "11111111-1111-1111-1111-111111111111"}) { id title } }`,
		Context:       ctx,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("createDesigns: %v", res.Errors)
	}
	if len(inner.rows["Tickets"]) != 1 {
		t.Fatalf("expected 1 anchor row, got %d", len(inner.rows["Tickets"]))
	}
	if got := fmt.Sprint(inner.rows["Tickets"][0]["owner_user_id"]); got != "caller-1" {
		t.Errorf("stored owner_user_id = %q, want caller-1", got)
	}
}

// TestCreateInput_ScopedNoGroupNoResolver: a @scoped create with no
// group_id and no group resolver is refused with the engine's own
// message, never a raw database error.
func TestCreateInput_ScopedNoGroupNoResolver(t *testing.T) {
	s := parseSchema(t, stampedDSL)
	src := &stubSource{rows: map[string][]map[string]any{}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	ctx := auth.WithUser(context.Background(), auth.User{ID: "caller-1", Kind: "human"})
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createProjects(input: {title: "x"}) { id } }`,
		Context:       ctx,
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected engine group_id error, got none")
	}
	msg := res.Errors[0].Message
	if !strings.Contains(msg, "group_id is required") {
		t.Errorf("error = %q, want engine 'group_id is required'", msg)
	}
	if strings.Contains(strings.ToLower(msg), "not null") || strings.Contains(strings.ToLower(msg), "null value") {
		t.Errorf("error = %q, must not be a raw database NOT NULL violation", msg)
	}
	if len(src.rows["Projects"]) != 0 {
		t.Errorf("no row should have been inserted, got %d", len(src.rows["Projects"]))
	}
}

// TestCreateInput_UnstampedRequiredStillRejected: a table with a
// non-null, no-default column nothing stamps still rejects a create
// that omits it at GraphQL validation.
func TestCreateInput_UnstampedRequiredStillRejected(t *testing.T) {
	s := parseSchema(t, stampedDSL)
	src := &stubSource{rows: map[string][]map[string]any{}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	ctx := auth.WithUser(context.Background(), auth.User{ID: "caller-1", Kind: "human"})
	res := graphql.Do(graphql.Params{
		Schema: gqlSchema,
		RequestString: `mutation { createProjects(input: {groupId: "11111111-1111-1111-1111-111111111111"}) { id } }`,
		Context:       ctx,
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected validation error for missing title, got none")
	}
	if len(src.rows["Projects"]) != 0 {
		t.Errorf("no row should have been inserted, got %d", len(src.rows["Projects"]))
	}
}
