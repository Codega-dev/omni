//go:build integration

package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/graphql-go/graphql"
)

// moveRaceDSL is the move hook's Postgres fixture: the anchor plus one
// typed kind, the workflow tables, and TicketLog so the log tests read
// real rows.
const moveRaceDSL = `
table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  name         text      filter
  category     enum(open,in_progress,done,dropped)  ?  filter sort
  state_type   enum(todo,in_progress,done,dropped)   ?  filter sort
  turn         enum(human,computer)  ?  filter
  handler      text  ?
}
table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
  roles           jsonb ?
  guard           text  ?
}
table Tickets {
  id          uuid  pk  default(gen_random_uuid())
  kind        text      filter sort default('ticket')
  path        ltree     filter sort
  parent_id   uuid  ?   ->Tickets.id  filter
  title       text      filter sort
  state_id    uuid  ?   ->WorkflowStates.id  filter
  assignee_id uuid  ?   filter
}
table TicketLog {
  id            uuid  pk  default(gen_random_uuid())
  group_id      uuid  ?
  ticket_id     uuid      filter
  kind          text      filter
  status        text      filter
  message       text
  transition    text  ?
  actor_id      uuid  ?
  from_state_id uuid  ?
  to_state_id   uuid  ?
  data          jsonb ?
  created_at    timestamptz  ?  default(now())  sort
}
ticket Bugs {
}
`

// TestIntegration_TicketMoveRace pins the conditional write: two movers
// that both read state A cannot both succeed. The hook hands the state
// it checked to the write path; the anchor UPDATE carries
// AND state_id = <checked id>. Exactly one mover wins and the other
// fails with the moved message, writing nothing else. Both the anchor
// (updateTickets) and the typed-kind (updateBugs) paths are covered.
func TestIntegration_TicketMoveRace(t *testing.T) {
	const dsl = moveRaceDSL
	h := newHarness(t, dsl)
	ctx := context.Background()

	seed := func(kind string) (newID, workID, shipID string) {
		t.Helper()
		mk := func(name, cat string) string {
			var id string
			if err := h.pool.QueryRow(ctx,
				`INSERT INTO workflowstates (ticket_kind, name, category, state_type, turn) VALUES ($1, $2, $3, 'todo', 'human') RETURNING id::text`,
				kind, name, cat).Scan(&id); err != nil {
				t.Fatalf("seed state %s/%s: %v", kind, name, err)
			}
			return id
		}
		newID, workID, shipID = mk("new", "open"), mk("work", "in_progress"), mk("ship", "done")
		if _, err := h.pool.Exec(ctx,
			`INSERT INTO workflowtransitions (from_state_id, to_state_id, name) VALUES ($1, $2, 'GoWork'), ($1, $3, 'GoShip')`,
			newID, workID, shipID); err != nil {
			t.Fatalf("seed edges: %v", err)
		}
		return newID, workID, shipID
	}

	race := func(createMut, updateMut, kind string) {
		t.Helper()
		newID, workID, shipID := seed(kind)
		data := h.queryOK(fmt.Sprintf(`mutation { %s(input: {title: "racer", stateId: %q}) { id } }`, createMut, newID))
		id := jsonField(t, data, createMut, "id")

		reset := func() {
			t.Helper()
			if _, err := h.pool.Exec(ctx, `UPDATE tickets SET state_id = $1::uuid WHERE id = $2::uuid`, newID, id); err != nil {
				t.Fatalf("reset state: %v", err)
			}
		}

		type outcome struct {
			data string
			err  string
		}
		var last [2]outcome
		for attempt := 0; attempt < 10; attempt++ {
			reset()
			start := make(chan struct{})
			var wg sync.WaitGroup
			results := make([]outcome, 2)
			targets := []string{workID, shipID}
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					res := graphql.Do(graphql.Params{
						Schema:        h.schema,
						RequestString: fmt.Sprintf(`mutation { %s(id: %q, input: {stateId: %q}) { id } }`, updateMut, id, targets[i]),
						Context:       context.Background(),
					})
					if len(res.Errors) > 0 {
						results[i].err = fmt.Sprint(res.Errors[0])
					} else {
						results[i].data = "moved"
					}
				}(i)
			}
			close(start)
			wg.Wait()
			last[0], last[1] = results[0], results[1]
			ok, moved := 0, 0
			for _, r := range results {
				if r.data == "moved" {
					ok++
				}
				if strings.Contains(r.err, "moved since it was read") {
					moved++
				}
			}
			if ok == 1 && moved == 1 {
				return // exactly one winner, one lost race
			}
		}
		t.Fatalf("%s: no attempt gave one win plus one moved refusal: %v then %v", updateMut, last[0], last[1])
	}

	t.Run("anchor", func(t *testing.T) {
		race("createTickets", "updateTickets", "ticket")
	})
	t.Run("typed kind", func(t *testing.T) {
		race("createBugs", "updateBugs", "bugs")
	})
}

// TestIntegration_TicketMoveLog pins the resolver wiring: every decided
// move writes one TicketLog transition row — ok with the transition
// name after the write, denied with the denial as the message.
func TestIntegration_TicketMoveLog(t *testing.T) {
	h := newHarness(t, moveRaceDSL)
	ctx := context.Background()

	var newID, workID string
	mk := func(name, cat string) string {
		var id string
		if err := h.pool.QueryRow(ctx,
			`INSERT INTO workflowstates (ticket_kind, name, category, state_type, turn) VALUES ('ticket', $1, $2, 'todo', 'human') RETURNING id::text`,
			name, cat).Scan(&id); err != nil {
			t.Fatalf("seed state %s: %v", name, err)
		}
		return id
	}
	newID, workID = mk("new", "open"), mk("work", "in_progress")
	if _, err := h.pool.Exec(ctx,
		`INSERT INTO workflowtransitions (from_state_id, to_state_id, name) VALUES ($1, $2, 'GoWork')`,
		newID, workID); err != nil {
		t.Fatalf("seed edge: %v", err)
	}

	data := h.queryOK(fmt.Sprintf(`mutation { createTickets(input: {title: "logged", stateId: %q}) { id } }`, newID))
	id := jsonField(t, data, "createTickets", "id")
	h.queryOK(fmt.Sprintf(`mutation { updateTickets(id: %q, input: {stateId: %q}) { id } }`, id, workID))
	_, res := h.query(fmt.Sprintf(`mutation { updateTickets(id: %q, input: {stateId: %q}) { id } }`, id, newID))
	if len(res.Errors) == 0 || !strings.Contains(fmt.Sprint(res.Errors[0]), "rule 2") {
		t.Fatalf("expected a rule 2 refusal, got %v", res.Errors)
	}

	rows, err := h.pool.Query(ctx,
		`SELECT status, transition, from_state_id::text, to_state_id::text, message FROM ticketlog ORDER BY created_at, kind`)
	if err != nil {
		t.Fatalf("read ticketlog: %v", err)
	}
	defer rows.Close()
	type row struct{ status, transition, from, to, message string }
	var got []row
	for rows.Next() {
		var r row
		var tr, from, to *string
		if err := rows.Scan(&r.status, &tr, &from, &to, &r.message); err != nil {
			t.Fatalf("scan ticketlog: %v", err)
		}
		if tr != nil {
			r.transition = *tr
		}
		if from != nil {
			r.from = *from
		}
		if to != nil {
			r.to = *to
		}
		got = append(got, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("ticketlog rows: %v", err)
	}
	// Filing the ticket is not a move: only the move and the denial log.
	if len(got) != 2 {
		t.Fatalf("ticketlog rows = %+v, want moved + denied", got)
	}
	if got[0].status != "ok" || got[0].transition != "GoWork" || got[0].from != newID || got[0].to != workID {
		t.Errorf("moved row = %+v, want ok GoWork", got[0])
	}
	if got[0].message != "moved to work via GoWork" {
		t.Errorf("moved message = %q", got[0].message)
	}
	if got[1].status != "denied" || !strings.Contains(got[1].message, "rule 2") {
		t.Errorf("denied row = %+v, want the rule 2 denial", got[1])
	}
	if got[1].from != workID || got[1].to != newID {
		t.Errorf("denied row = %+v, want from work to new", got[1])
	}
}

// moveTemplateDSL is the anchor-template Postgres fixture: the anchor
// plus the template tables and one templated kind (TemplateTickets)
// whose workflow keys on template_id.
const moveTemplateDSL = `
table Groups {
  id    uuid  pk  default(gen_random_uuid())
  name  text
  path  ltree
}

table Users {
  id    uuid  pk  default(gen_random_uuid())
  email text
  kind  text
}

table Tickets {
  id           uuid  pk  default(gen_random_uuid())
  group_id     uuid  ?   ->Groups.id  filter
  kind         text      filter sort default('ticket')
  path         ltree     filter sort
  parent_id    uuid  ?   ->Tickets.id  filter
  title        text      filter sort
  state_id     uuid  ?   ->WorkflowStates.id  filter
  assignee_id  uuid  ?   ->Users.id  filter
}

table TicketTemplates {
  id                uuid  pk  default(gen_random_uuid())
  name              text      filter
  initial_state_id  uuid  ?   ->WorkflowStates.id
}

table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  template_id  uuid  ?   ->TicketTemplates.id  filter
  name         text      filter
  category     enum(open,in_progress,done,dropped)  ?  filter sort
  state_type   enum(todo,in_progress,done,dropped)   ?  filter sort
  turn         enum(human,computer)  ?  filter
  handler      text  ?
}

table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
  roles           jsonb ?
  guard           text  ?
}

table TicketLog {
  id            uuid  pk  default(gen_random_uuid())
  group_id      uuid  ?
  ticket_id     uuid      filter
  kind          text      filter
  status        text      filter
  message       text
  transition    text  ?
  actor_id      uuid  ?
  from_state_id uuid  ?
  to_state_id   uuid  ?
  data          jsonb ?
  created_at    timestamptz  ?  default(now())  sort
}

ticket TemplateTickets {
  template_id  uuid  ?  ->TicketTemplates.id  filter
}
`

// TestIntegration_TicketMoveAnchorTemplate moves a templated ticket
// along its own template edge through the generic updateTickets
// mutation: the anchor path resolves the workflow from the template,
// the move succeeds, and one ok TicketLog row is written.
func TestIntegration_TicketMoveAnchorTemplate(t *testing.T) {
	h := newHarness(t, moveTemplateDSL)
	ctx := context.Background()

	var templateID string
	if err := h.pool.QueryRow(ctx,
		`INSERT INTO tickettemplates (name) VALUES ('tmpl') RETURNING id::text`).Scan(&templateID); err != nil {
		t.Fatalf("seed template: %v", err)
	}
	var firstID, secondID string
	mk := func(name, cat string) string {
		var id string
		if err := h.pool.QueryRow(ctx,
			`INSERT INTO workflowstates (template_id, name, category, state_type, turn) VALUES ($1::uuid, $2, $3, 'todo', 'human') RETURNING id::text`,
			templateID, name, cat).Scan(&id); err != nil {
			t.Fatalf("seed state %s: %v", name, err)
		}
		return id
	}
	firstID, secondID = mk("first", "open"), mk("second", "done")
	if _, err := h.pool.Exec(ctx,
		`INSERT INTO workflowtransitions (from_state_id, to_state_id, name) VALUES ($1::uuid, $2::uuid, 'Close')`,
		firstID, secondID); err != nil {
		t.Fatalf("seed edge: %v", err)
	}
	if _, err := h.pool.Exec(ctx,
		`UPDATE tickettemplates SET initial_state_id = $1::uuid WHERE id = $2::uuid`, firstID, templateID); err != nil {
		t.Fatalf("seed entry: %v", err)
	}

	data := h.queryOK(fmt.Sprintf(
		`mutation { createTemplateTickets(input: {title: "templ", templateId: %q, stateId: %q}) { id } }`,
		templateID, firstID))
	id := jsonField(t, data, "createTemplateTickets", "id")

	h.queryOK(fmt.Sprintf(`mutation { updateTickets(id: %q, input: {stateId: %q}) { id } }`, id, secondID))

	var stateID string
	if err := h.pool.QueryRow(ctx, `SELECT state_id::text FROM tickets WHERE id = $1::uuid`, id).Scan(&stateID); err != nil {
		t.Fatalf("read ticket state: %v", err)
	}
	if stateID != secondID {
		t.Fatalf("state_id = %s, want %s (the anchor move did not land)", stateID, secondID)
	}

	var n int
	if err := h.pool.QueryRow(ctx,
		`SELECT count(*) FROM ticketlog WHERE ticket_id = $1::uuid AND status = 'ok'`, id).Scan(&n); err != nil {
		t.Fatalf("count ticketlog: %v", err)
	}
	if n != 1 {
		t.Fatalf("ok ticketlog rows = %d, want 1", n)
	}
}

// moveTypedGuardDSL is the typed-guard Postgres fixture: the anchor and
// workflow tables without templates, plus one typed kind (Bugs) whose
// guard reads its own columns.
const moveTypedGuardDSL = `
table Groups {
  id    uuid  pk  default(gen_random_uuid())
  name  text
  path  ltree
}

table Users {
  id    uuid  pk  default(gen_random_uuid())
  email text
  kind  text
}

table Tickets {
  id           uuid  pk  default(gen_random_uuid())
  group_id     uuid  ?   ->Groups.id  filter
  kind         text      filter sort default('ticket')
  path         ltree     filter sort
  parent_id    uuid  ?   ->Tickets.id  filter
  title        text      filter sort
  state_id     uuid  ?   ->WorkflowStates.id  filter
  assignee_id  uuid  ?   ->Users.id  filter
}

table WorkflowStates {
  id           uuid  pk  default(gen_random_uuid())
  ticket_kind  text  ?   filter
  name         text      filter
  category     enum(open,in_progress,done,dropped)  ?  filter sort
  state_type   enum(todo,in_progress,done,dropped)   ?  filter sort
  turn         enum(human,computer)  ?  filter
  handler      text  ?
}

table WorkflowTransitions {
  id              uuid  pk  default(gen_random_uuid())
  from_state_id   uuid      ->WorkflowStates.id  filter
  to_state_id     uuid      ->WorkflowStates.id  filter
  name            text
  roles           jsonb ?
  guard           text  ?
}

table TicketLog {
  id            uuid  pk  default(gen_random_uuid())
  group_id      uuid  ?
  ticket_id     uuid      filter
  kind          text      filter
  status        text      filter
  message       text
  transition    text  ?
  actor_id      uuid  ?
  from_state_id uuid  ?
  to_state_id   uuid  ?
  data          jsonb ?
  created_at    timestamptz  ?  default(now())  sort
}

ticket Bugs {
  component  text ?
  source     text ?
  file_path  text ?
}
`

// TestIntegration_TicketMoveTypedGuardBothMutations moves typed Bugs
// through updateTickets and updateBugs under a guard on the kind's own
// columns: both mutations give the same verdict, and every decided move
// files one TicketLog row.
func TestIntegration_TicketMoveTypedGuardBothMutations(t *testing.T) {
	h := newHarness(t, moveTypedGuardDSL)
	ctx := context.Background()

	mk := func(name, cat string) string {
		var id string
		if err := h.pool.QueryRow(ctx,
			`INSERT INTO workflowstates (ticket_kind, name, category, state_type, turn) VALUES ('bugs', $1, $2, 'todo', 'human') RETURNING id::text`,
			name, cat).Scan(&id); err != nil {
			t.Fatalf("seed state %s: %v", name, err)
		}
		return id
	}
	detected, confirmed := mk("detected", "open"), mk("confirmed", "in_progress")
	guard := `v2:{"op":"and","args":[` +
		`{"op":"not_empty","ref":"ticket.component","msg":"no component — producer must place this finding"},` +
		`{"op":"not_empty","ref":"ticket.source","msg":"no source — producer must place this finding"},` +
		`{"op":"not_empty","ref":"ticket.filePath","msg":"no file path — producer must place this finding"}]}`
	if _, err := h.pool.Exec(ctx,
		`INSERT INTO workflowtransitions (from_state_id, to_state_id, name, guard) VALUES ($1::uuid, $2::uuid, 'Confirm', $3)`,
		detected, confirmed, guard); err != nil {
		t.Fatalf("seed edge: %v", err)
	}

	create := func(title string, full bool) string {
		cols := ""
		if full {
			cols = `component: "core", source: "scan", filePath: "a.go",`
		}
		data := h.queryOK(fmt.Sprintf(`mutation { createBugs(input: {title: %q, %s stateId: %q}) { id } }`, title, cols, detected))
		return jsonField(t, data, "createBugs", "id")
	}
	count := func(id, status string) int {
		var n int
		if err := h.pool.QueryRow(ctx,
			`SELECT count(*) FROM ticketlog WHERE ticket_id = $1::uuid AND status = $2 AND transition = 'Confirm'`,
			id, status).Scan(&n); err != nil {
			t.Fatalf("count ticketlog: %v", err)
		}
		return n
	}
	stateOf := func(id string) string {
		var s string
		if err := h.pool.QueryRow(ctx, `SELECT state_id::text FROM tickets WHERE id = $1::uuid`, id).Scan(&s); err != nil {
			t.Fatalf("read state: %v", err)
		}
		return s
	}
	moves := map[string]string{
		"updateTickets": `mutation { updateTickets(id: %q, input: {stateId: %q}) { id } }`,
		"updateBugs":    `mutation { updateBugs(id: %q, input: {stateId: %q}) { id } }`,
	}

	for name, tmpl := range moves {
		id := create("ok-"+name, true)
		h.queryOK(fmt.Sprintf(tmpl, id, confirmed))
		if got := stateOf(id); got != confirmed {
			t.Errorf("%s: state_id = %s, want %s", name, got, confirmed)
		}
		if n := count(id, "ok"); n != 1 {
			t.Errorf("%s: ok Confirm rows = %d, want 1", name, n)
		}
	}
	for name, tmpl := range moves {
		id := create("bad-"+name, false)
		_, res := h.query(fmt.Sprintf(tmpl, id, confirmed))
		msg := fmt.Sprint(res.Errors)
		if len(res.Errors) == 0 || !strings.Contains(msg, "rule 4") || !strings.Contains(msg, "no component") {
			t.Fatalf("%s: expected a rule 4 'no component' refusal, got %v", name, res.Errors)
		}
		if got := stateOf(id); got != detected {
			t.Errorf("%s: state_id = %s, want unchanged %s", name, got, detected)
		}
		var n int
		if err := h.pool.QueryRow(ctx,
			`SELECT count(*) FROM ticketlog WHERE ticket_id = $1::uuid AND status = 'denied'`, id).Scan(&n); err != nil {
			t.Fatalf("count denied: %v", err)
		}
		if n != 1 {
			t.Errorf("%s: denied rows = %d, want 1", name, n)
		}
	}
}

// TestIntegration_TicketTakeRace pins the conditional take: two callers
// assigning themselves the same unassigned ticket with ifUnassigned:
// true cannot both succeed. The anchor UPDATE carries AND assignee_id IS
// NULL; exactly one wins, the other fails with the already-assigned
// message, and the stored assignee is the winner. Both the anchor
// (updateTickets) and the typed-kind (updateBugs) paths are covered.
func TestIntegration_TicketTakeRace(t *testing.T) {
	const (
		userA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		userB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	)
	ctx := context.Background()

	race := func(t *testing.T, h *harness, updateMut, id string) {
		t.Helper()
		type outcome struct {
			assignee string
			err      string
		}
		for attempt := 0; attempt < 5; attempt++ {
			if _, err := h.pool.Exec(ctx, `UPDATE tickets SET assignee_id = NULL WHERE id = $1::uuid`, id); err != nil {
				t.Fatalf("%s: reset assignee: %v", updateMut, err)
			}
			start := make(chan struct{})
			var wg sync.WaitGroup
			results := [2]outcome{}
			users := [2]string{userA, userB}
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-start
					res := graphql.Do(graphql.Params{
						Schema:        h.schema,
						RequestString: fmt.Sprintf(`mutation { %s(id: %q, input: {assigneeId: %q}, ifUnassigned: true) { id } }`, updateMut, id, users[i]),
						Context:       context.Background(),
					})
					if len(res.Errors) > 0 {
						results[i].err = res.Errors[0].Message
						return
					}
					results[i].assignee = users[i]
				}(i)
			}
			close(start)
			wg.Wait()
			winner := ""
			failed := 0
			for _, r := range results {
				if r.assignee != "" {
					if winner != "" {
						t.Fatalf("%s attempt %d: both callers won: %+v", updateMut, attempt, results)
					}
					winner = r.assignee
					continue
				}
				failed++
				if !strings.Contains(r.err, "is already assigned; nothing was written") {
					t.Fatalf("%s attempt %d: loser error = %q, want the already-assigned refusal", updateMut, attempt, r.err)
				}
			}
			if winner == "" || failed != 1 {
				t.Fatalf("%s attempt %d: results = %+v, want one winner and one already-assigned error", updateMut, attempt, results)
			}
			var stored string
			if err := h.pool.QueryRow(ctx, `SELECT assignee_id::text FROM tickets WHERE id = $1::uuid`, id).Scan(&stored); err != nil {
				t.Fatalf("%s: read assignee: %v", updateMut, err)
			}
			if stored != winner {
				t.Fatalf("%s attempt %d: stored assignee = %s, want winner %s", updateMut, attempt, stored, winner)
			}
		}
	}

	seedState := func(t *testing.T, h *harness, kind, name string) string {
		t.Helper()
		var id string
		if err := h.pool.QueryRow(ctx,
			`INSERT INTO workflowstates (ticket_kind, name, category, state_type, turn) VALUES ($1, $2, 'open', 'todo', 'human') RETURNING id::text`,
			kind, name).Scan(&id); err != nil {
			t.Fatalf("seed state %s/%s: %v", kind, name, err)
		}
		return id
	}

	t.Run("anchor", func(t *testing.T) {
		h := newHarness(t, moveRaceDSL)
		stateID := seedState(t, h, "ticket", "take-open")
		data := h.queryOK(fmt.Sprintf(`mutation { createTickets(input: {title: "taker", stateId: %q}) { id } }`, stateID))
		id := jsonField(t, data, "createTickets", "id")
		race(t, h, "updateTickets", id)
	})
	t.Run("typed kind", func(t *testing.T) {
		h := newHarness(t, moveRaceDSL)
		stateID := seedState(t, h, "bugs", "take-open")
		data := h.queryOK(fmt.Sprintf(`mutation { createBugs(input: {title: "taker", stateId: %q}) { id } }`, stateID))
		id := jsonField(t, data, "createBugs", "id")
		race(t, h, "updateBugs", id)
	})
}
