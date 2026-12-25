package engine

import (
	"context"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/parser"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// Create anchoring at GraphQL level (Epic 1187.1): a caller who is a
// member of A and B but holds write only in A is refused a create that
// names group B (single and bulk), and a create naming no group still
// lands in their single direct membership.

func newScopedCreateSchema(t *testing.T, groups GroupResolver, eng *permissions.Engine, scope WriteScope, rows []map[string]any) (graphql.Schema, *stubSource, *Hooks) {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(scopedWriteDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	src := &stubSource{rows: map[string][]map[string]any{"Invoices": rows}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	RegisterScopedHooks(s, hooks, groups)
	if eng != nil {
		RegisterPermissionHooks(hooks, eng, nil, scope, src, s)
	}
	gqlSchema, err := BuildGraphQLSchemaWithGroups(s, src, nil, hooks, groups, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema, src, hooks
}

func TestScopedCreate_NamingForeignGroupRefused(t *testing.T) {
	eng := grantsIn("system.a")
	s, _ := parser.Parse("t.dsl", []byte(scopedWriteDSL))
	_, _, hooks := newScopedCreateSchema(t, staticGroups("system.a", "system.b"), eng, anchorScope{}, nil)
	ctx := auth.WithUser(context.Background(), auth.User{ID: "u-ab", Kind: "human"})
	// group_id "system.b" is the requested anchor; Visible covers both
	// groups, so the anchor decides.
	if err := hooks.RunBeforeCreate(ctx, s.Tables["Invoices"], map[string]any{"group_id": "system.b"}); err == nil {
		t.Fatal("create naming B with an A-only grant must be refused")
	}
	if err := hooks.RunBeforeCreate(ctx, s.Tables["Invoices"], map[string]any{"group_id": "system.a"}); err != nil {
		t.Fatalf("create naming A: %v", err)
	}
}

func TestScopedCreate_NoGroupAutoFillsSingleDirect(t *testing.T) {
	gqlSchema, src := newScopedWriteSchema(t, staticGroups("g7"), nil)
	res := scopedWriteDo(t, gqlSchema, scopedWriteUserCtx("u-a"),
		`mutation { createInvoices(input: { amount: 9 }) { id groupId } }`)
	if len(res.Errors) > 0 {
		t.Fatalf("no-group create: %v", res.Errors)
	}
	if len(src.rows["Invoices"]) != 1 || src.rows["Invoices"][0]["group_id"] != "g7" {
		t.Fatalf("no-group create did not land in the direct group: %+v", src.rows["Invoices"])
	}
}

func TestScopedCreateBulk_NamingForeignGroupRefused(t *testing.T) {
	eng := grantsIn("system.a")
	gqlSchema, src, _ := newScopedCreateSchema(t, staticGroups("system.a", "system.b"), eng, anchorScope{}, nil)
	res := scopedWriteDo(t, gqlSchema, scopedWriteUserCtx("u-ab"),
		`mutation { createInvoicesBulk(input: [{ amount: 1, groupId: "system.b" }]) { id } }`)
	if len(res.Errors) == 0 {
		t.Fatal("bulk create naming B with an A-only grant must be refused")
	}
	if len(src.rows["Invoices"]) != 0 {
		t.Fatalf("bulk create wrote rows: %+v", src.rows["Invoices"])
	}
}
