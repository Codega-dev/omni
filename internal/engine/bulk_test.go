package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
)

// TestCreateBulkInsertsAll exercises the createXBulk path: N rows in
// the input list each run through Insert + hooks, returned in order.
func TestCreateBulkInsertsAll(t *testing.T) {
	s := parseSchema(t, `
table Chunks {
  id   uuid pk
  text text
}
`)
	src := &stubSource{rows: map[string][]map[string]any{"Chunks": {}}}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	res := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `mutation { createChunksBulk(input: [
			{ text: "a" },
			{ text: "b" },
			{ text: "c" }
		]) { text } }`,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	list, _ := res.Data.(map[string]any)["createChunksBulk"].([]any)
	if len(list) != 3 {
		t.Fatalf("got %d rows, want 3: %#v", len(list), list)
	}
}

// TestSchemaRegistersBulkFieldsForTablesNotFiles confirms file blocks
// don't get the bulk variant (they go through requestUpload), while
// plain tables do.
func TestSchemaRegistersBulkFieldsForTablesNotFiles(t *testing.T) {
	s := parseSchema(t, `
table Chunks {
  id   uuid pk
  text text
}

file Attachments {
  id           uuid       pk
  filename     text
  mime_type    text
  storage_key  text       hidden
  size_bytes   int
  confirmed_at timestamptz ?
  @storage(local)
}
`)
	src := &stubSource{}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	mut := gqlSchema.MutationType()
	if _, ok := mut.Fields()["createChunksBulk"]; !ok {
		t.Errorf("createChunksBulk missing — tables should get the bulk variant")
	}
	if _, ok := mut.Fields()["createAttachmentsBulk"]; ok {
		t.Errorf("createAttachmentsBulk should not be emitted on a file block")
	}
}

// TestCreateBulkSurfacesMidBatchError confirms a per-row failure
// short-circuits the rest of the batch with the error bubbled out.
func TestCreateBulkSurfacesMidBatchError(t *testing.T) {
	s := parseSchema(t, `
table Things {
  id   uuid pk
  name text
}
`)
	src := &rejectingStub{
		stubSource: stubSource{rows: map[string][]map[string]any{"Things": {}}},
		rejectAt:   1,
	}
	gqlSchema, _ := BuildGraphQLSchema(s, src, nil, nil)
	res := graphql.Do(graphql.Params{
		Schema:  gqlSchema,
		Context: context.Background(),
		RequestString: `mutation { createThingsBulk(input: [
			{ name: "ok" },
			{ name: "bad" },
			{ name: "never reached" }
		]) { name } }`,
	})
	if len(res.Errors) == 0 {
		t.Fatal("expected mid-batch error")
	}
	if !strings.Contains(res.Errors[0].Message, "rejected") {
		t.Errorf("unexpected error: %v", res.Errors[0])
	}
}

// rejectingStub fails the Nth Insert (zero-indexed) — used to
// exercise mid-batch error semantics.
type rejectingStub struct {
	stubSource
	rejectAt int
	seen     int
}

func (r *rejectingStub) Insert(ctx context.Context, t ir.TableDef, values map[string]any, returningCols []string) (map[string]any, error) {
	defer func() { r.seen++ }()
	if r.seen == r.rejectAt {
		return nil, errRejected{}
	}
	return r.stubSource.Insert(ctx, t, values, returningCols)
}

type errRejected struct{}

func (errRejected) Error() string { return "rejected" }
