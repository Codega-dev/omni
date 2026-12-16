//go:build integration

package engine

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// ticketTestDSL is a miniature of the planned framework shape: the
// Tickets anchor (tree + shared identity), one cross-cutting table
// FK-ing the anchor, and two typed kinds.
const ticketTestDSL = `
table Users {
  id    uuid pk default(gen_random_uuid())
  email text unique
}

table Tickets {
  id           uuid    pk default(gen_random_uuid())
  kind         text        filter sort default('ticket')
  path         ltree       filter sort
  parent_id    uuid    ?   ->Tickets.id  filter
  title        text        filter sort
  description  text    ?
  owner_user_id  uuid    ?   ->Users.id  filter
}

table TicketNotes {
  id        uuid pk default(gen_random_uuid())
  ticket_id uuid ->Tickets.id  filter
  body      text
}

ticket Epics {
}

ticket Requirements {
  component text ?  filter sort
  origin    enum(authored, extracted, inherited)  filter default('authored')
  test_ref  text ?  filter
}

ticket Bugs {
  requirement_id  uuid ?  ->Requirements.id  filter
}
`

// createEpic makes an Epics ticket (a second, empty-extension kind used
// as a generic parent / FK target in these engine-mechanics tests) and
// returns its id.
func createEpic(t *testing.T, h *harness, title string) string {
	t.Helper()
	data := h.queryOK(fmt.Sprintf(
		`mutation { createEpics(input: {title: %q}) { id kind path } }`, title))
	return jsonField(t, data, "createEpics", "id")
}

// jsonField digs data["<root>"]["<field>"] out of a marshalled data
// payload without a full decode round-trip in every test.
func jsonField(t *testing.T, data, root, field string) string {
	t.Helper()
	marker := fmt.Sprintf(`"%s":`, field)
	i := strings.Index(data, marker)
	if i < 0 {
		t.Fatalf("field %q not in %s", field, data)
	}
	rest := data[i+len(marker):]
	if !strings.HasPrefix(rest, `"`) {
		t.Fatalf("field %q is not a string in %s", field, data)
	}
	end := strings.Index(rest[1:], `"`)
	return rest[1 : 1+end]
}

// TestTickets_CreateWritesBothRows: a typed create lands one anchor row
// (kind stamped, path computed) and one extension row sharing the id,
// and the merged object comes back through the view.
func TestTickets_CreateWritesBothRows(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	data := h.queryOK(`mutation { createRequirements(input: {title: "must parse", origin: extracted, testRef: "p.go:TestParse"}) { id kind title origin testRef path } }`)
	id := jsonField(t, data, "createRequirements", "id")
	if !strings.Contains(data, `"kind":"requirements"`) {
		t.Errorf("kind not stamped: %s", data)
	}
	if !strings.Contains(data, `"origin":"extracted"`) || !strings.Contains(data, `"testRef":"p.go:TestParse"`) {
		t.Errorf("extension columns missing from merged row: %s", data)
	}

	var kind, path string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT kind, path::text FROM tickets WHERE id = $1`, id).Scan(&kind, &path); err != nil {
		t.Fatalf("anchor row: %v", err)
	}
	if kind != "requirements" || path == "" {
		t.Errorf("anchor kind=%q path=%q", kind, path)
	}
	var origin string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT origin FROM requirements_data WHERE id = $1`, id).Scan(&origin); err != nil {
		t.Fatalf("extension row: %v", err)
	}
	if origin != "extracted" {
		t.Errorf("extension origin = %q", origin)
	}
}

// TestTickets_NestUnderOtherKind: a requirement parented under a ticket
// of another kind gets a path below its parent's — the tree crosses kinds
// through the anchor.
func TestTickets_NestUnderOtherKind(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	compID := createEpic(t, h, "glimmer/inputs")
	data := h.queryOK(fmt.Sprintf(
		`mutation { createRequirements(input: {title: "child", parentId: %q}) { id path } }`, compID))
	reqID := jsonField(t, data, "createRequirements", "id")

	var below bool
	if err := h.pool.QueryRow(context.Background(),
		`SELECT r.path <@ c.path FROM tickets r, tickets c WHERE r.id = $1 AND c.id = $2`,
		reqID, compID).Scan(&below); err != nil {
		t.Fatalf("path check: %v", err)
	}
	if !below {
		t.Error("requirement path is not below its parent")
	}
}

// TestTickets_ViewFiltersMixedColumns: one query filters on an anchor
// column (title) AND an extension column (origin), sorts on an anchor
// column — the flattened view makes them all local.
func TestTickets_ViewFiltersMixedColumns(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	for i, origin := range []string{"authored", "extracted", "extracted"} {
		h.queryOK(fmt.Sprintf(
			`mutation { createRequirements(input: {title: "req %d", origin: %s}) { id } }`, i, origin))
	}
	data := h.queryOK(`{ requirements(filter: {origin: {_eq: extracted}}, orderBy: [{field: TITLE, direction: DESC}]) { title origin } }`)
	if strings.Count(data, `"origin":"extracted"`) != 2 || strings.Contains(data, `"origin":"authored"`) {
		t.Errorf("filter on extension column failed: %s", data)
	}
	if strings.Index(data, "req 2") > strings.Index(data, "req 1") {
		t.Errorf("order on anchor column failed: %s", data)
	}
}

// TestTickets_FilterByComponent: requirements are read like any other
// table — a plain filter on the denormalized `component` column selects a
// component's own rows (_eq) or a component plus its ancestors (_in). This
// is the flat filter the context-page bindings and the mci store both use
// in place of a Components tree.
func TestTickets_FilterByComponent(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	for _, c := range []string{"glimmer", "glimmer/inputs", "glimmer/inputs/alert"} {
		h.queryOK(fmt.Sprintf(
			`mutation { createRequirements(input: {title: %q, component: %q}) { id } }`, "req for "+c, c))
	}

	// _eq: just the leaf component's own requirement.
	data := h.queryOK(`{ requirements(filter: {component: {_eq: "glimmer/inputs/alert"}}) { component } }`)
	if strings.Count(data, `"component":`) != 1 || !strings.Contains(data, `"component":"glimmer/inputs/alert"`) {
		t.Errorf("_eq filter wrong: %s", data)
	}

	// _in: the leaf plus its ancestors (own + inherited), not unrelated ones.
	data = h.queryOK(`{ requirements(filter: {component: {_in: ["glimmer", "glimmer/inputs"]}}) { component } }`)
	if strings.Count(data, `"component":`) != 2 {
		t.Errorf("_in count: %s", data)
	}
	if !strings.Contains(data, `"component":"glimmer"`) || !strings.Contains(data, `"component":"glimmer/inputs"`) {
		t.Errorf("_in members: %s", data)
	}
	if strings.Contains(data, `"component":"glimmer/inputs/alert"`) {
		t.Errorf("_in leaked the leaf: %s", data)
	}
}

// TestTickets_DescendantOfAcrossKinds: the ltree filter shortcut works
// on the flattened def — "requirements under this anchor subtree" is one
// query.
func TestTickets_DescendantOfAcrossKinds(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	aID := createEpic(t, h, "glimmer")
	bID := createEpic(t, h, "garnish")
	h.queryOK(fmt.Sprintf(`mutation { createRequirements(input: {title: "under a", parentId: %q}) { id } }`, aID))
	h.queryOK(fmt.Sprintf(`mutation { createRequirements(input: {title: "under b", parentId: %q}) { id } }`, bID))

	var aPath string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT path::text FROM tickets WHERE id = $1`, aID).Scan(&aPath); err != nil {
		t.Fatalf("parent path: %v", err)
	}
	data := h.queryOK(fmt.Sprintf(
		`{ requirements(filter: {pathDescendantOf: %q}) { title } }`, aPath))
	if !strings.Contains(data, "under a") || strings.Contains(data, "under b") {
		t.Errorf("descendant filter wrong: %s", data)
	}
}

// TestTickets_UpdateSplitsByOwnership: one update patching an anchor
// column and an extension column writes both physical rows.
func TestTickets_UpdateSplitsByOwnership(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	data := h.queryOK(`mutation { createRequirements(input: {title: "before"}) { id } }`)
	id := jsonField(t, data, "createRequirements", "id")

	out := h.queryOK(fmt.Sprintf(
		`mutation { updateRequirements(id: %q, input: {title: "after", testRef: "x.go:TestX"}) { title testRef } }`, id))
	if !strings.Contains(out, `"title":"after"`) || !strings.Contains(out, `"testRef":"x.go:TestX"`) {
		t.Errorf("merged update result wrong: %s", out)
	}
	var title, ref string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT t.title, x.test_ref FROM tickets t JOIN requirements_data x ON x.id = t.id WHERE t.id = $1`,
		id).Scan(&title, &ref); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if title != "after" || ref != "x.go:TestX" {
		t.Errorf("physical rows: title=%q ref=%q", title, ref)
	}
}

// TestTickets_DeleteCascades: deleting the logical ticket removes the
// anchor row AND the extension row (pk=fk ON DELETE CASCADE).
func TestTickets_DeleteCascades(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	data := h.queryOK(`mutation { createRequirements(input: {title: "doomed"}) { id } }`)
	id := jsonField(t, data, "createRequirements", "id")

	h.queryOK(fmt.Sprintf(`mutation { deleteRequirements(id: %q) }`, id))
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT (SELECT count(*) FROM tickets WHERE id = $1) + (SELECT count(*) FROM requirements_data WHERE id = $1)`,
		id).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Errorf("rows remaining after delete: %d", n)
	}
}

// TestTickets_CrossCuttingFKs: a table FK-ing the anchor accepts any
// kind's id — use case #3 (comments/links work uniformly).
func TestTickets_CrossCuttingFKs(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	compID := createEpic(t, h, "glimmer")
	data := h.queryOK(`mutation { createRequirements(input: {title: "r"}) { id } }`)
	reqID := jsonField(t, data, "createRequirements", "id")

	for _, id := range []string{compID, reqID} {
		h.queryOK(fmt.Sprintf(
			`mutation { createTicketNotes(input: {ticketId: %q, body: "note"}) { id } }`, id))
	}
	out := h.queryOK(`{ ticketNotes { ticketId } }`)
	if strings.Count(out, `"ticketId"`) != 2 {
		t.Errorf("cross-cutting notes: %s", out)
	}
}

// TestTickets_AnchorGuardRejectsTypedKind: direct anchor writes cannot
// claim a typed kind's discriminator.
func TestTickets_AnchorGuardRejectsTypedKind(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	_, res := h.query(`mutation { createTickets(input: {title: "sneaky", kind: "requirements"}) { id } }`)
	if len(res.Errors) == 0 {
		t.Fatal("expected the anchor guard to reject kind=requirements")
	}
	if !strings.Contains(res.Errors[0].Message, "typed mutations") {
		t.Errorf("unexpected error: %v", res.Errors[0])
	}
	// The plain generic kind remains writable directly.
	h.queryOK(`mutation { createTickets(input: {title: "plain"}) { id } }`)
}

// TestTickets_KindAndPathNotWritable: the create input exposes neither
// `kind` (engine-stamped) nor `path` (ltree auto-computed).
func TestTickets_KindAndPathNotWritable(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	_, res := h.query(`mutation { createRequirements(input: {title: "x", kind: "bugs"}) { id } }`)
	if len(res.Errors) == 0 {
		t.Error("kind accepted as input — must be engine-stamped only")
	}
	_, res = h.query(`mutation { createRequirements(input: {title: "x", path: "a.b"}) { id } }`)
	if len(res.Errors) == 0 {
		t.Error("path accepted as input — must be auto-computed only")
	}
}

// TestTickets_ReparentRejected: parent_id is create-time only, same as
// every ltree tree in the engine.
func TestTickets_ReparentRejected(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	compID := createEpic(t, h, "glimmer")
	data := h.queryOK(`mutation { createRequirements(input: {title: "r"}) { id } }`)
	reqID := jsonField(t, data, "createRequirements", "id")

	_, res := h.query(fmt.Sprintf(
		`mutation { updateRequirements(id: %q, input: {parentId: %q}) { id } }`, reqID, compID))
	if len(res.Errors) == 0 || !strings.Contains(res.Errors[0].Message, "reparenting") {
		t.Errorf("expected reparent rejection, got %v", res.Errors)
	}
}

// TestTickets_FKRelationTraversal: the flattened def's FK columns keep
// their one-hop relation fields (a requirement → its parent, here an epic
// of another kind, through the shared anchor parent_id).
func TestTickets_FKRelationTraversal(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	parentID := createEpic(t, h, "glimmer")
	h.queryOK(fmt.Sprintf(`mutation { createRequirements(input: {title: "child", parentId: %q}) { id } }`, parentID))

	out := h.queryOK(`{ requirements { title parent { title kind } } }`)
	if !strings.Contains(out, `"title":"glimmer"`) || !strings.Contains(out, `"kind":"epics"`) {
		t.Errorf("parent relation traversal: %s", out)
	}
}

// TestTickets_TypedRelationTraversal: an FK that targets a ticket kind
// (bug.requirement_id -> Requirements.id) resolves its relation to the
// kind's flattened view, so the related row's TYPED columns (origin,
// testRef) are selectable — not just the shared anchor columns. This is
// the cross-kind join that a bare anchor FK could not express.
func TestTickets_TypedRelationTraversal(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	data := h.queryOK(
		`mutation { createRequirements(input: {title: "r", origin: extracted, testRef: "x_test.go:TestX"}) { id } }`)
	reqID := jsonField(t, data, "createRequirements", "id")
	h.queryOK(fmt.Sprintf(
		`mutation { createBugs(input: {title: "b", requirementId: %q}) { id } }`, reqID))

	out := h.queryOK(`{ bugs { title requirement { origin testRef } } }`)
	if !strings.Contains(out, `"origin":"extracted"`) {
		t.Errorf("typed column origin not traversed through the cross-kind relation: %s", out)
	}
	if !strings.Contains(out, `"testRef":"x_test.go:TestX"`) {
		t.Errorf("typed column testRef not traversed through the cross-kind relation: %s", out)
	}
}

// TestTickets_EmptyExtension: a ticket kind with no declared fields
// (Epics) still round-trips create/read/delete.
func TestTickets_EmptyExtension(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	id := createEpic(t, h, "solo")
	out := h.queryOK(`{ epics { id title kind } }`)
	if !strings.Contains(out, `"kind":"epics"`) {
		t.Errorf("epics read: %s", out)
	}
	h.queryOK(fmt.Sprintf(`mutation { deleteEpics(id: %q) }`, id))
}

// TestTickets_DescriptionLivesOnAnchor: description is an anchor field;
// a value written through a kind's create lands on tickets.description,
// reads back through both the anchor and the kind, and an update through
// the kind moves it on the anchor.
func TestTickets_DescriptionLivesOnAnchor(t *testing.T) {
	h := newHarness(t, ticketTestDSL)
	data := h.queryOK(`mutation { createRequirements(input: {title: "t", description: "body"}) { id description } }`)
	id := jsonField(t, data, "createRequirements", "id")
	if !strings.Contains(data, `"description":"body"`) {
		t.Fatalf("create response: %s", data)
	}
	var desc *string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT description FROM tickets WHERE id = $1`, id).Scan(&desc); err != nil {
		t.Fatalf("anchor row: %v", err)
	}
	if desc == nil || *desc != "body" {
		t.Fatalf("anchor description = %v", desc)
	}
	q1 := h.queryOK(`{ tickets { description } }`)
	if !strings.Contains(q1, `"description":"body"`) {
		t.Errorf("tickets query: %s", q1)
	}
	q2 := h.queryOK(`{ requirements { description } }`)
	if !strings.Contains(q2, `"description":"body"`) {
		t.Errorf("requirements query: %s", q2)
	}
	h.queryOK(fmt.Sprintf(`mutation { updateRequirements(id: %q, input: {description: "changed"}) { description } }`, id))
	var desc2 *string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT description FROM tickets WHERE id = $1`, id).Scan(&desc2); err != nil {
		t.Fatalf("anchor row: %v", err)
	}
	if desc2 == nil || *desc2 != "changed" {
		t.Fatalf("anchor description after update = %v", desc2)
	}
}
