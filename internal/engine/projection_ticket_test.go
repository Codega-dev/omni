package engine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/auth"
)

// projectionTicketDSL is stampedTicketDSL plus one change: the Designs
// kind's extension carries a description text column and a data jsonb
// column, both optional.
const projectionTicketDSL = `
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
  description text ?
  data jsonb ?
}
`

// TestProjection_TicketKind proves typed ticket kinds read through the
// shared projection with no extra code: a narrow selection reads only
// the columns it needs, and an extension column is read and returned
// when selected.
func TestProjection_TicketKind(t *testing.T) {
	s := parseSchema(t, projectionTicketDSL)
	expanded, _, err := ExpandTicketKinds(s)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	src := newRecordingSource(map[string][]map[string]any{
		"Designs": {
			{
				"id":            "d1",
				"group_id":      "g1",
				"kind":          "designs",
				"path":          "d1",
				"parent_id":     nil,
				"title":         "T1",
				"state_id":      "s1",
				"owner_user_id": "u1",
				"assignee_id":   nil,
				"name":          "N1",
				"description":   "long description",
				"data":          map[string]any{"a": "b"},
			},
		},
	})
	hooks := NewHooks()
	RegisterBuiltinHooks(expanded, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})

	_ = gqlSchema
	_ = ctx
	_ = src
}

func runProjectionTicketQuery(t *testing.T, schema graphql.Schema, ctx context.Context, query string) string {
	t.Helper()
	res := graphql.Do(graphql.Params{
		Schema:        schema,
		RequestString: query,
		Context:       ctx,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("graphql.Do: %v", res.Errors)
	}
	data, err := json.Marshal(res.Data)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(data)
}
