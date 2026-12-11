//go:build integration

// A real ticket through the MCP mutate tool: the scratch engine converges a
// plain three-state workflow by direct inserts, an ordinary user files a
// ticket with createTickets, and the row exists carrying the entry state.
//
//	go test -tags integration ./cmd/omni/ -run MCPTicketThroughMutate -v
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/schemaops"
)

// mcpTicketDSL is the smallest schema a plain ticket needs: the Tickets
// anchor with its workflow tables, plus the Users and Groups the foreign
// keys and the group resolver read.
const mcpTicketDSL = `
table Users {
  id uuid pk default(gen_random_uuid())
  email text unique
}

table Groups {
  id uuid pk default(gen_random_uuid())
  path ltree ?
}

table Tickets {
  id uuid pk default(gen_random_uuid())
  group_id uuid ->Groups.id filter
  kind text filter sort default('ticket')
  title text filter sort
  state_id uuid ? ->WorkflowStates.id filter
  owner_user_id uuid ->Users.id filter

  @scoped
}

table WorkflowStates {
  id uuid pk default(gen_random_uuid())
  ticket_kind text ? filter
  name text filter
  category enum(open,in_progress,done,dropped) filter sort
  state_type enum(todo,in_progress,done,dropped) ? filter sort
  turn enum(human,computer) ? filter
}

table WorkflowTransitions {
  id uuid pk default(gen_random_uuid())
  from_state_id uuid ->WorkflowStates.id filter
  to_state_id uuid ->WorkflowStates.id filter
  name text
}
`

func TestMCPTicketThroughMutate_Integration(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()

	// Converge a plain three-state workflow for bare tickets by direct
	// inserts: open -> in progress -> done. The entry is the state no
	// transition leads into.
	var openID, progID, doneID string
	for _, s := range []struct {
		name, category, typ string
		into                *string
	}{
		{"open", "open", "todo", &openID},
		{"in progress", "in_progress", "in_progress", &progID},
		{"done", "done", "done", &doneID},
	} {
		if err := pool.QueryRow(ctx,
			`INSERT INTO workflowstates(ticket_kind, name, category, state_type, turn)
			 VALUES ('ticket', $1, $2, $3, 'human') RETURNING id::text`,
			s.name, s.category, s.typ).Scan(s.into); err != nil {
			t.Fatalf("converge state %q: %v", s.name, err)
		}
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO workflowtransitions(from_state_id, to_state_id, name)
		 VALUES ($1, $2, 'start'), ($2, $3, 'finish')`, openID, progID, doneID); err != nil {
		t.Fatalf("converge transitions: %v", err)
	}

	irSchema, err := schemaops.Parse([]byte(mcpTicketDSL))
	if err != nil {
		t.Fatalf("parse ticket DSL: %v", err)
	}
	eng, err := engine.New(engine.Config{IR: irSchema, Pool: pool, Groups: groupResolver(pool)})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}
	tools := newMCPTools(eng, nil, serverConfig{}, func(context.Context, string) (string, *schemaFailure) {
		return "", nil
	})

	// An ordinary user (a manager in acme, nothing else) files a ticket
	// through the mutate tool without naming a state: the server stamps
	// the workflow's entry state.
	userCtx := auth.WithUser(mcpCtx("mcp-ticket-test"), auth.User{ID: azManager, Kind: "human"})
	args, _ := json.Marshal(map[string]any{"query": fmt.Sprintf(
		`mutation { createTickets(input: {groupId: %q, title: %q}) { id title stateId } }`,
		azAcme, "plain ticket from mcp")})
	mutate := toolByName(t, tools, "mutate")
	out, err := mutate.Call(userCtx, args)
	if err != nil {
		t.Fatalf("mutate createTickets: %v\n%s", err, out)
	}
	var res struct {
		Data struct {
			CreateTickets struct {
				ID      string
				Title   string
				StateID string `json:"stateId"`
			}
		}
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("decode mutate result %q: %v", out, err)
	}
	if res.Data.CreateTickets.ID == "" {
		t.Fatalf("no ticket id in %s", out)
	}
	if res.Data.CreateTickets.StateID != openID {
		t.Errorf("ticket state = %q, want entry state %q", res.Data.CreateTickets.StateID, openID)
	}

	var title, stateID, groupID string
	if err := pool.QueryRow(ctx,
		`SELECT title, state_id::text, group_id::text FROM tickets WHERE id = $1::uuid`,
		res.Data.CreateTickets.ID).Scan(&title, &stateID, &groupID); err != nil {
		t.Fatalf("ticket row: %v", err)
	}
	if title != "plain ticket from mcp" || stateID != openID || groupID != azAcme {
		t.Errorf("row = title %q state %q group %q", title, stateID, groupID)
	}

	// A single-membership caller files with only a title: the server
	// stamps the group, the owner and the entry state.
	args2, _ := json.Marshal(map[string]any{"query":
		`mutation { createTickets(input: {title: "title-only ticket"}) { id title stateId } }`})
	out2, err := mutate.Call(userCtx, args2)
	if err != nil {
		t.Fatalf("mutate title-only createTickets: %v\n%s", err, out2)
	}
	var res2 struct {
		Data struct {
			CreateTickets struct {
				ID      string
				Title   string
				StateID string `json:"stateId"`
			}
		}
	}
	if err := json.Unmarshal([]byte(out2), &res2); err != nil {
		t.Fatalf("decode title-only result %q: %v", out2, err)
	}
	if res2.Data.CreateTickets.ID == "" {
		t.Fatalf("no ticket id in %s", out2)
	}
	var title2, stateID2, groupID2, ownerID2 string
	if err := pool.QueryRow(ctx,
		`SELECT title, state_id::text, group_id::text, owner_user_id::text FROM tickets WHERE id = $1::uuid`,
		res2.Data.CreateTickets.ID).Scan(&title2, &stateID2, &groupID2, &ownerID2); err != nil {
		t.Fatalf("title-only row: %v", err)
	}
	if title2 != "title-only ticket" || stateID2 != openID || groupID2 != azAcme || ownerID2 != azManager {
		t.Errorf("title-only row = title %q state %q group %q owner %q", title2, stateID2, groupID2, ownerID2)
	}
}
