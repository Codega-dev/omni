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

	t.Run("narrow", func(t *testing.T) {
		got := runProjectionTicketQuery(t, gqlSchema, ctx, `{ designs { id stateId } }`)
		cols := lastListDesignsCols(t, src)
		for _, col := range []string{"id", "state_id", "group_id", "owner_user_id", "parent_id"} {
			if !ticketColsContain(cols, col) {
				t.Errorf("list Designs cols = %v, missing %q", cols, col)
			}
		}
		for _, col := range []string{"description", "data", "title", "kind"} {
			if ticketColsContain(cols, col) {
				t.Errorf("list Designs cols = %v, must not contain %q", cols, col)
			}
		}
		if want := `{"designs":[{"id":"d1","stateId":"s1"}]}`; got != want {
			t.Errorf("data = %s, want %s", got, want)
		}
	})

	t.Run("description", func(t *testing.T) {
		got := runProjectionTicketQuery(t, gqlSchema, ctx, `{ designs { id description } }`)
		cols := lastListDesignsCols(t, src)
		if !ticketColsContain(cols, "description") {
			t.Errorf("list Designs cols = %v, missing description", cols)
		}
		if ticketColsContain(cols, "data") {
			t.Errorf("list Designs cols = %v, must not contain data", cols)
		}
		if want := `{"designs":[{"description":"long description","id":"d1"}]}`; got != want {
			t.Errorf("data = %s, want %s", got, want)
		}
	})
}

func lastListDesignsCols(t *testing.T, src *recordingSource) []string {
	t.Helper()
	reads := src.readsOf("list", "Designs")
	if len(reads) == 0 {
		t.Fatalf("no list Designs read recorded")
	}
	return reads[len(reads)-1].cols
}

func ticketColsContain(cols []string, col string) bool {
	for _, c := range cols {
		if c == col {
			return true
		}
	}
	return false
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
