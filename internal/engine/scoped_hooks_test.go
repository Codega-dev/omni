package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
)

// scopedDSL is the canonical @scoped table — a group_id FK and the
// directive. Tests cover the four phases the scoping hook gates.
const scopedDSL = `
table Invoices {
  id       uuid pk
  group_id uuid ? ->Invoices.id
  amount   int
  @scoped
}
`

func staticGroups(ids ...string) GroupResolver {
	return func(_ context.Context) (GroupSet, error) {
		return GroupSet{Direct: ids, Visible: ids}, nil
	}
}

// staticSubtree builds a resolver with an expanded Visible set: the
// caller directly holds direct and may see visible (direct plus its
// subtree).
func staticSubtree(direct []string, visible []string) GroupResolver {
	return func(_ context.Context) (GroupSet, error) {
		return GroupSet{Direct: direct, Visible: visible}, nil
	}
}

func newScopedSchema(t *testing.T, groups GroupResolver, rows []map[string]any) (graphql.Schema, *stubSource) {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(scopedDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{"Invoices": rows}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterScopedHooks(s, hooks, groups)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema, src
}

// TestScoped_List_OnlyOwnGroup: the user belongs to g1; the list
// surfaces only rows with group_id = g1.
func TestScoped_List_OnlyOwnGroup(t *testing.T) {
	rows := []map[string]any{
		{"id": "i1", "group_id": "g1", "amount": 1},
		{"id": "i2", "group_id": "g2", "amount": 2},
		{"id": "i3", "group_id": "g1", "amount": 3},
	}
	gqlSchema, _ := newScopedSchema(t, staticGroups("g1"), rows)

	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ invoices { id amount } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"id":"i1"`) || !strings.Contains(string(data), `"id":"i3"`) {
		t.Errorf("expected i1 and i3, got %s", data)
	}
	if strings.Contains(string(data), `"id":"i2"`) {
		t.Errorf("expected i2 (other group) excluded, got %s", data)
	}
}

// TestScoped_List_NoMembershipSeesNothing: user with no groups gets
// nothing on a @scoped table.
func TestScoped_List_NoMembershipSeesNothing(t *testing.T) {
	rows := []map[string]any{
		{"id": "i1", "group_id": "g1", "amount": 1},
	}
	gqlSchema, _ := newScopedSchema(t, staticGroups(), rows)
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ invoices { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if string(data) != `{"invoices":[]}` {
		t.Errorf("expected empty list, got %s", data)
	}
}

// TestScoped_ByID_RejectsOtherGroup: getByID for a row in a foreign
// group fails with an authorization-style error.
func TestScoped_ByID_RejectsOtherGroup(t *testing.T) {
	rows := []map[string]any{
		{"id": "i1", "group_id": "g2", "amount": 1},
	}
	gqlSchema, _ := newScopedSchema(t, staticGroups("g1"), rows)
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ invoicesByID(id: "i1") { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected scoping error")
	}
	if !strings.Contains(res.Errors[0].Message, "outside") {
		t.Errorf("error = %v, want scope message", res.Errors[0])
	}
}

// TestScoped_ByID_AcceptsUUIDBytesGroupID guards the regression where a row's
// group_id arrived as the [16]byte that pgx returns for uuid columns (not a
// string), so the AfterRead string assertion produced "" and rejected an
// in-scope row. The byID path relies on AfterRead, so it exercises the fix.
func TestScoped_ByID_AcceptsUUIDBytesGroupID(t *testing.T) {
	g := uuid.New()
	rows := []map[string]any{
		{"id": "i1", "group_id": [16]byte(g), "amount": 1},
	}
	gqlSchema, _ := newScopedSchema(t, staticGroups(g.String()), rows)
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ invoicesByID(id: "i1") { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("in-scope [16]byte group_id should be accepted, got: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"id":"i1"`) {
		t.Errorf("expected i1 returned, got %s", data)
	}
}

// TestScoped_Create_AutofillsSingleGroup: a user with exactly one
// group can omit group_id and it gets filled in.
func TestScoped_Create_AutofillsSingleGroup(t *testing.T) {
	gqlSchema, src := newScopedSchema(t, staticGroups("g7"), nil)
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createInvoices(input: { amount: 9 }) { id groupId amount } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	if len(src.rows["Invoices"]) != 1 {
		t.Fatalf("expected 1 row inserted, got %d", len(src.rows["Invoices"]))
	}
	if src.rows["Invoices"][0]["group_id"] != "g7" {
		t.Errorf("group_id = %v, want g7", src.rows["Invoices"][0]["group_id"])
	}
}

// TestScoped_Create_RejectsForeignGroup: explicit group_id outside
// the caller's memberships is rejected.
func TestScoped_Create_RejectsForeignGroup(t *testing.T) {
	gqlSchema, src := newScopedSchema(t, staticGroups("g7"), nil)
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createInvoices(input: { amount: 9, groupId: "g8" }) { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected rejection of foreign group_id")
	}
	if len(src.rows["Invoices"]) != 0 {
		t.Errorf("no row should have been inserted; got %d", len(src.rows["Invoices"]))
	}
}

// TestScoped_Subtree_ListSeesDescendants: a caller with one direct
// membership in acme (Visible: acme plus its child acme.sales) lists
// rows in both groups and nothing in the sibling tree globex.
func TestScoped_Subtree_ListSeesDescendants(t *testing.T) {
	rows := []map[string]any{
		{"id": "i1", "group_id": "acme", "amount": 1},
		{"id": "i2", "group_id": "acme.sales", "amount": 2},
		{"id": "i3", "group_id": "globex", "amount": 3},
	}
	gqlSchema, _ := newScopedSchema(t,
		staticSubtree([]string{"acme"}, []string{"acme", "acme.sales"}), rows)

	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ invoices { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"id":"i1"`) || !strings.Contains(string(data), `"id":"i2"`) {
		t.Errorf("expected i1 (acme) and i2 (acme.sales), got %s", data)
	}
	if strings.Contains(string(data), `"id":"i3"`) {
		t.Errorf("expected i3 (globex) excluded, got %s", data)
	}
}

// TestScoped_Subtree_AutofillUsesDirect: with one direct membership
// in acme but two visible groups, a create without group_id still
// auto-fills acme. Auto-fill keys on Direct, not Visible, so a
// parent-group admin stays a single-group caller.
func TestScoped_Subtree_AutofillUsesDirect(t *testing.T) {
	gqlSchema, src := newScopedSchema(t,
		staticSubtree([]string{"acme"}, []string{"acme", "acme.sales"}), nil)
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createInvoices(input: { amount: 9 }) { id groupId amount } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	if len(src.rows["Invoices"]) != 1 {
		t.Fatalf("expected 1 row inserted, got %d", len(src.rows["Invoices"]))
	}
	if src.rows["Invoices"][0]["group_id"] != "acme" {
		t.Errorf("group_id = %v, want acme", src.rows["Invoices"][0]["group_id"])
	}
}

// TestScoped_Subtree_CreateInDescendantAccepted: naming a child group
// of the caller's membership is accepted.
func TestScoped_Subtree_CreateInDescendantAccepted(t *testing.T) {
	acme := uuid.New().String()
	sales := uuid.New().String()
	gqlSchema, src := newScopedSchema(t,
		staticSubtree([]string{acme}, []string{acme, sales}), nil)
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createInvoices(input: { amount: 9, groupId: "` + sales + `" }) { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	if len(src.rows["Invoices"]) != 1 {
		t.Fatalf("expected 1 row inserted, got %d", len(src.rows["Invoices"]))
	}
}

// TestScoped_Subtree_CreateOutsideRejected: naming a group outside
// the caller's subtree is rejected.
func TestScoped_Subtree_CreateOutsideRejected(t *testing.T) {
	acme := uuid.New().String()
	sales := uuid.New().String()
	outside := uuid.New().String()
	gqlSchema, src := newScopedSchema(t,
		staticSubtree([]string{acme}, []string{acme, sales}), nil)
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createInvoices(input: { amount: 9, groupId: "` + outside + `" }) { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected rejection of group_id outside the subtree")
	}
	if len(src.rows["Invoices"]) != 0 {
		t.Errorf("no row should have been inserted; got %d", len(src.rows["Invoices"]))
	}
}

// TestScoped_Subtree_UnauthenticatedListsNothing: a caller with
// empty (not nil) sets sees nothing on a @scoped table.
func TestScoped_Subtree_UnauthenticatedListsNothing(t *testing.T) {
	rows := []map[string]any{
		{"id": "i1", "group_id": "acme", "amount": 1},
	}
	empty := func(_ context.Context) (GroupSet, error) {
		return GroupSet{Direct: []string{}, Visible: []string{}}, nil
	}
	gqlSchema, _ := newScopedSchema(t, empty, rows)
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ invoices { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if string(data) != `{"invoices":[]}` {
		t.Errorf("expected empty list, got %s", data)
	}
}

// TestScoped_Create_RequiresGroupWhenAmbiguous: a user with multiple
// memberships must specify which group the row belongs to.
func TestScoped_Create_RequiresGroupWhenAmbiguous(t *testing.T) {
	gqlSchema, src := newScopedSchema(t, staticGroups("g7", "g8"), nil)
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createInvoices(input: { amount: 9 }) { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected ambiguity error")
	}
	if !strings.Contains(res.Errors[0].Message, "belongs to") {
		t.Errorf("error = %v, want 'belongs to N groups' message", res.Errors[0].Message)
	}
	if len(src.rows["Invoices"]) != 0 {
		t.Errorf("no insert expected, got %d", len(src.rows["Invoices"]))
	}
}

const scopedTreeDSL = `
table Groups {
  id   uuid pk
  name text
}
table Folders {
  id        uuid pk
  group_id  uuid ->Groups.id
  name      text
  parent_id uuid ? ->Folders.id
  path      ltree ?
  @scoped
}
`

func TestScoped_ParentOutsideScope_CreateRejected(t *testing.T) {
	const g1 = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	const g2 = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	const p1 = "cccccccc-cccc-cccc-cccc-cccccccccccc"
	s, err := parser.Parse("t.dsl", []byte(scopedTreeDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{
		"Folders": {
			{"id": p1, "name": "p", "path": "p1", "group_id": g2, "parent_id": nil},
		},
	}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks, WithGroupResolver(staticGroups(g1)))
	RegisterScopedHooks(s, hooks, staticGroups(g1))
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createFolders(input: { name: "c", groupId: "` + g1 + `", parentId: "` + p1 + `" }) { id } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected parent-outside-scope rejection")
	}
	if !strings.Contains(res.Errors[0].Message, "not found") {
		t.Errorf("error = %v, want not-found", res.Errors[0].Message)
	}
}

func TestScoped_ParentOutsideScope_MoveRejected(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(scopedTreeDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{
		"Folders": {
			{"id": "c1", "name": "c", "path": "c1", "group_id": "g1", "parent_id": nil},
			{"id": "p2", "name": "p", "path": "p2", "group_id": "g2", "parent_id": nil},
		},
	}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks, WithGroupResolver(staticGroups("g1")))
	RegisterScopedHooks(s, hooks, staticGroups("g1"))
	tbl := s.Tables["Folders"]
	input := map[string]any{"parent_id": "p2"}
	if err := hooks.RunBeforeUpdate(context.Background(), tbl, "c1", input); err == nil {
		t.Fatal("expected move-under-foreign-parent rejection")
	} else if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("error = %v, want not-found", err)
	}
}

const scopedLinkDSL = `
table Groups {
  id   uuid pk
  name text
}
table Tickets {
  id        uuid pk
  group_id  uuid ->Groups.id
  title     text
  path      ltree ?
  parent_id uuid ? ->Tickets.id
  @scoped
}
table TicketLinks {
  id             uuid pk
  group_id       uuid ->Groups.id
  from_ticket_id uuid ->Tickets.id
  to_ticket_id   uuid ->Tickets.id
  kind           text
  @scoped
}
`

func newLinkSchema(t *testing.T, groups GroupResolver, tickets []map[string]any) (*stubSource, *Hooks) {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(scopedLinkDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{
		"Tickets":     tickets,
		"TicketLinks": {},
	}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks, WithGroupResolver(groups))
	return src, hooks
}

func TestScoped_LinkForeignEndpointRejected(t *testing.T) {
	src, hooks := newLinkSchema(t, staticGroups("g1"), []map[string]any{
		{"id": "a", "group_id": "g1", "path": "a", "title": "a"},
		{"id": "b", "group_id": "g2", "path": "b", "title": "b"},
	})
	s, _ := parser.Parse("t.dsl", []byte(scopedLinkDSL))
	tbl := s.Tables["TicketLinks"]
	input := map[string]any{"from_ticket_id": "a", "to_ticket_id": "b", "kind": "blocks", "group_id": "g1"}
	if err := hooks.RunBeforeCreate(context.Background(), tbl, input); err == nil {
		t.Fatal("expected foreign-endpoint rejection")
	} else if !strings.Contains(err.Error(), "not found") {
		t.Fatalf("error = %v, want not-found", err)
	}
	_ = src
}

func TestScoped_LinkSelfRejected(t *testing.T) {
	_, hooks := newLinkSchema(t, staticGroups("g1"), []map[string]any{
		{"id": "a", "group_id": "g1", "path": "a", "title": "a"},
	})
	s, _ := parser.Parse("t.dsl", []byte(scopedLinkDSL))
	tbl := s.Tables["TicketLinks"]
	input := map[string]any{"from_ticket_id": "a", "to_ticket_id": "a", "kind": "blocks", "group_id": "g1"}
	if err := hooks.RunBeforeCreate(context.Background(), tbl, input); err == nil {
		t.Fatal("expected self-link rejection")
	} else if !strings.Contains(err.Error(), "itself") {
		t.Fatalf("error = %v, want itself", err)
	}
}

func TestScoped_LinkRelatesToNormalised(t *testing.T) {
	_, hooks := newLinkSchema(t, staticGroups("g1"), []map[string]any{
		{"id": "a", "group_id": "g1", "path": "a", "title": "a"},
		{"id": "b", "group_id": "g1", "path": "b", "title": "b"},
	})
	s, _ := parser.Parse("t.dsl", []byte(scopedLinkDSL))
	tbl := s.Tables["TicketLinks"]
	input := map[string]any{"from_ticket_id": "b", "to_ticket_id": "a", "kind": "relates_to", "group_id": "g1"}
	if err := hooks.RunBeforeCreate(context.Background(), tbl, input); err != nil {
		t.Fatalf("relates_to: %v", err)
	}
	if input["from_ticket_id"] != "a" || input["to_ticket_id"] != "b" {
		t.Errorf("relates_to not canonicalised: %+v", input)
	}
}

func TestScoped_LinkUnknownKindRejected(t *testing.T) {
	_, hooks := newLinkSchema(t, staticGroups("g1"), []map[string]any{
		{"id": "a", "group_id": "g1", "path": "a", "title": "a"},
		{"id": "b", "group_id": "g1", "path": "b", "title": "b"},
	})
	s, _ := parser.Parse("t.dsl", []byte(scopedLinkDSL))
	tbl := s.Tables["TicketLinks"]
	input := map[string]any{"from_ticket_id": "a", "to_ticket_id": "b", "kind": "blocked_by", "group_id": "g1"}
	if err := hooks.RunBeforeCreate(context.Background(), tbl, input); err == nil {
		t.Fatal("expected unknown-kind rejection for blocked_by")
	}
}
