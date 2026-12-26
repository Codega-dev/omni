package engine

import (
	"fmt"
	"reflect"
	"testing"

	"example.com/omni/internal/permissions"
)

// movesCountRows is accessRows with n bugs, all in state stateID, and
// extraStates more workflow states that no transition touches.
func movesCountRows(n int, stateID string, extraStates int) map[string][]map[string]any {
	rows := accessRows()
	tickets := make([]map[string]any, n)
	bugs := make([]map[string]any, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("b%03d", i)
		tickets[i] = map[string]any{"id": id, "group_id": "g1", "kind": "bugs", "title": id, "state_id": stateID, "assignee_id": nil}
		bugs[i] = map[string]any{"id": id, "group_id": "g1", "kind": "bugs", "title": id, "state_id": stateID, "assignee_id": nil, "data": map[string]any{}, "severity": "low"}
	}
	rows["Tickets"], rows["Bugs"] = tickets, bugs
	for i := 0; i < extraStates; i++ {
		rows["WorkflowStates"] = append(rows["WorkflowStates"], map[string]any{
			"id": fmt.Sprintf("00000000-0000-4000-8000-0000000001%02d", i), "name": fmt.Sprintf("extra%d", i),
			"ticket_kind": "bugs", "category": "open", "state_type": "todo", "turn": "human",
		})
	}
	return rows
}

// TestRowAccess_MovesReadsFollowEdges pins what a list of tickets
// selecting moves costs. A board asks for moves on hundreds of tickets
// in one request; when every row asked the move rules about every
// workflow state (and read the stored row again for each), a list of 50
// tickets in a 142-state vocabulary took seconds. The reads must follow
// the edges out of each row's state: none for a row whose state has no
// edge out, the same number per row however many states the vocabulary
// holds, and one read of the edges per from state per request.
func TestRowAccess_MovesReadsFollowEdges(t *testing.T) {
	const (
		stateNew  = "00000000-0000-4000-8000-000000000001"
		stateWork = "00000000-0000-4000-8000-000000000002"
		stateShip = "00000000-0000-4000-8000-000000000003"
	)
	allow := func() *permissions.Engine {
		return accessEngine(func(q permissions.Query) []permissions.Rule {
			return []permissions.Rule{{Effect: permissions.EffectAllow}}
		})
	}
	// run lists n bugs in stateID and returns the source reads the
	// request made and each row's moves.
	run := func(n int, stateID string, extraStates int) (reads []string, moves [][]any) {
		t.Helper()
		sch, src, _, _ := accessSchema(t, movesCountRows(n, stateID, extraStates), allow(), nil)
		res := accessQuery(t, sch, accessCtx("u1"), `{ bugs { id _access { moves } } }`)
		list, _ := accessField(t, res, "bugs").([]any)
		if len(list) != n {
			t.Fatalf("listed %d bugs, want %d", len(list), n)
		}
		for _, row := range list {
			acc := row.(map[string]any)["_access"].(map[string]any)
			moves = append(moves, acc["moves"].([]any))
		}
		return src.log, moves
	}
	count := func(log []string, entry string) int {
		n := 0
		for _, l := range log {
			if l == entry {
				n++
			}
		}
		return n
	}

	// A state with no edge out: no moves, and the reads do not grow
	// with the rows. The edges out of the state are read once.
	ten, tenMoves := run(10, stateShip, 0)
	hundred, _ := run(100, stateShip, 0)
	for i, m := range tenMoves {
		if len(m) != 0 {
			t.Errorf("row %d in a state with no edge out: moves = %v, want []", i, m)
		}
	}
	if len(ten) != len(hundred) {
		t.Errorf("rows with no edge out: 10 rows = %d source reads, 100 rows = %d; want the same", len(ten), len(hundred))
	}
	if got := count(hundred, "list WorkflowTransitions"); got != 1 {
		t.Errorf("rows with no edge out: read the transitions %d times for 100 rows of one state, want 1", got)
	}
	if got := count(hundred, "list WorkflowStates"); got != 0 {
		t.Errorf("rows with no edge out: listed the workflow states %d times, want 0", got)
	}

	// A state with one edge out: every row answers that edge's target,
	// and the reads per row are the same in a 3-state vocabulary and
	// a 43-state one.
	small, smallMoves := run(10, stateNew, 0)
	large, largeMoves := run(10, stateNew, 40)
	for i := range smallMoves {
		if want := []any{stateWork}; !reflect.DeepEqual(smallMoves[i], want) || !reflect.DeepEqual(largeMoves[i], want) {
			t.Errorf("row %d: moves = %v (3 states), %v (43 states), want %v", i, smallMoves[i], largeMoves[i], want)
		}
	}
	t.Logf("10 rows, one edge out: %d source reads with 3 states, %d with 43; 100 rows, no edge out: %d", len(small), len(large), len(hundred))
	if len(small) != len(large) {
		t.Errorf("source reads grow with the workflow states: 3 states = %d reads, 43 states = %d", len(small), len(large))
	}
	// The stored row is read once per row, whatever the edges.
	for i := 0; i < 10; i++ {
		entry := fmt.Sprintf("getByID Bugs id=b%03d", i)
		if got := count(small, entry); got != 1 {
			t.Errorf("stored row b%03d read %d times, want 1", i, got)
		}
	}
	// And the per-row cost is constant: ten more rows cost the same
	// again, with no part of it growing faster than the rows.
	twenty, _ := run(20, stateNew, 0)
	thirty, _ := run(30, stateNew, 0)
	if a, b := len(twenty)-len(small), len(thirty)-len(twenty); a != b {
		t.Errorf("per-row reads are not constant: rows 11-20 cost %d reads, rows 21-30 cost %d", a, b)
	}
}
