//go:build integration

package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestIntegration_UpdatedAtMoves: updated_at is the time of a row's last
// change on a plain table, on a ticket written through its anchor, and on a
// typed ticket — also when only the kind's own columns change. The ticket
// board's "last 3 days" lanes and mci's steward read it as exactly that.
func TestIntegration_UpdatedAtMoves(t *testing.T) {
	dsl := strings.Replace(moveRaceDSL, "  assignee_id uuid  ?   filter\n}", "  assignee_id uuid  ?   filter\n  @timestamps\n}", 1)
	dsl = strings.Replace(dsl, "ticket Bugs {\n", "ticket Bugs {\n  severity  text  ?\n", 1) + `
table Notes {
  id    uuid  pk  default(gen_random_uuid())
  body  text
  @timestamps
}
`
	h := newHarness(t, dsl)
	ctx := context.Background()
	state := func(kind, name string) (id string) {
		t.Helper()
		if err := h.pool.QueryRow(ctx,
			`INSERT INTO workflowstates (ticket_kind, name, category, state_type, turn) VALUES ($1, $2, 'open', 'todo', 'human') RETURNING id::text`,
			kind, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	edge := func(from, to string) {
		t.Helper()
		if _, err := h.pool.Exec(ctx, `INSERT INTO workflowtransitions (from_state_id, to_state_id, name) VALUES ($1, $2, 'Go')`, from, to); err != nil {
			t.Fatal(err)
		}
	}
	ticketA, ticketB := state("ticket", "a"), state("ticket", "b")
	bugA, bugB := state("bugs", "a"), state("bugs", "b")
	edge(ticketA, ticketB)
	edge(bugA, bugB)

	for _, tc := range []struct{ name, table, create, update, input, patch string }{
		{"plain table", "notes", "createNotes", "updateNotes", `body: "x"`, `body: "y"`},
		{"ticket move", "tickets", "createTickets", "updateTickets", fmt.Sprintf(`title: "x", stateId: %q`, ticketA), fmt.Sprintf(`stateId: %q`, ticketB)},
		{"typed ticket move", "tickets", "createBugs", "updateBugs", fmt.Sprintf(`title: "x", stateId: %q`, bugA), fmt.Sprintf(`stateId: %q`, bugB)},
		{"typed ticket moved as a ticket", "tickets", "createBugs", "updateTickets", fmt.Sprintf(`title: "x", stateId: %q`, bugA), fmt.Sprintf(`stateId: %q`, bugB)},
		{"kind's own column", "tickets", "createBugs", "updateBugs", `title: "x"`, `severity: "high"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := jsonField(t, h.queryOK(fmt.Sprintf(`mutation { %s(input: {%s}) { id } }`, tc.create, tc.input)), tc.create, "id")
			// Age the row, so the bump cannot hide in the clock's resolution.
			if _, err := h.pool.Exec(ctx, `UPDATE `+tc.table+` SET created_at = now() - interval '5 days', updated_at = now() - interval '5 days' WHERE id = $1::uuid`, id); err != nil {
				t.Fatal(err)
			}
			returned := jsonField(t, h.queryOK(fmt.Sprintf(`mutation { %s(id: %q, input: {%s}) { id updatedAt } }`, tc.update, id, tc.patch)), tc.update, "updatedAt")
			var created, updated time.Time
			if err := h.pool.QueryRow(ctx, `SELECT created_at, updated_at FROM `+tc.table+` WHERE id = $1::uuid`, id).Scan(&created, &updated); err != nil {
				t.Fatal(err)
			}
			if time.Since(updated) > time.Hour {
				t.Errorf("updated_at = %v, still the old time", updated)
			}
			if time.Since(created) < 24*time.Hour {
				t.Errorf("created_at moved to %v", created)
			}
			if at, err := time.Parse(time.RFC3339Nano, returned); err != nil || time.Since(at) > time.Hour {
				t.Errorf("the mutation returned updatedAt %q (%v), want the new time", returned, err)
			}
		})
	}
}
