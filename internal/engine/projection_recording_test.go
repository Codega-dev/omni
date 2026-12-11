package engine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
)

type recordedRead struct {
	op, table string
	cols      []string
}

type recordingSource struct {
	*stubSource
	reads []recordedRead
}

func newRecordingSource(rows map[string][]map[string]any) *recordingSource {
	return &recordingSource{stubSource: &stubSource{rows: rows}}
}

func (r *recordingSource) List(ctx context.Context, t ir.TableDef, cols []string, opt ListOptions) ([]map[string]any, error) {
	r.reads = append(r.reads, recordedRead{op: "list", table: t.Name, cols: append([]string(nil), cols...)})
	rows, err := r.stubSource.List(ctx, t, cols, opt)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		trimmed := make(map[string]any, len(cols))
		for _, c := range cols {
			trimmed[c] = row[c]
		}
		out = append(out, trimmed)
	}
	return out, nil
}

func (r *recordingSource) LookupByIDs(ctx context.Context, t ir.TableDef, cols []string, ids []any) ([]map[string]any, error) {
	r.reads = append(r.reads, recordedRead{op: "lookupByIDs", table: t.Name, cols: append([]string(nil), cols...)})
	rows, err := r.stubSource.LookupByIDs(ctx, t, cols, ids)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		trimmed := make(map[string]any, len(cols))
		for _, c := range cols {
			trimmed[c] = row[c]
		}
		out = append(out, trimmed)
	}
	return out, nil
}

func (r *recordingSource) GetByID(ctx context.Context, t ir.TableDef, cols []string, id any) (map[string]any, error) {
	r.reads = append(r.reads, recordedRead{op: "getByID", table: t.Name, cols: append([]string(nil), cols...)})
	row, err := r.stubSource.GetByID(ctx, t, cols, id)
	if err != nil || row == nil {
		return row, err
	}
	trimmed := make(map[string]any, len(cols))
	for _, c := range cols {
		trimmed[c] = row[c]
	}
	return trimmed, nil
}

func (r *recordingSource) readsOf(op, table string) []recordedRead {
	out := make([]recordedRead, 0)
	for _, rd := range r.reads {
		if rd.op == op && rd.table == table {
			out = append(out, rd)
		}
	}
	return out
}

const projectionDSL = `
table Owners {
  id   uuid pk
  name text
  bio  text ?
}

table Editors {
  id   uuid pk
  name text
}

table Items {
  id        uuid pk
  owner_id  uuid ->Owners.id inverse(items)
  editor_id uuid ? ->Editors.id
  qty       int
  note      text ?
  meta      jsonb ?
}
`

func projectionRows() map[string][]map[string]any {
	return map[string][]map[string]any{
		"Owners": {
			{"id": "o1", "name": "Olga", "bio": "bio one"},
			{"id": "o2", "name": "Oscar", "bio": nil},
		},
		"Editors": {
			{"id": "e1", "name": "Edna"},
		},
		"Items": {
			{"id": "i1", "owner_id": "o1", "editor_id": "e1", "qty": 3, "note": "first note", "meta": map[string]any{"k": "a"}},
			{"id": "i2", "owner_id": "o1", "editor_id": nil, "qty": 5, "note": "second note", "meta": nil},
			{"id": "i3", "owner_id": "o2", "editor_id": "e1", "qty": 7, "note": "third note", "meta": map[string]any{"k": "b"}},
		},
	}
}

func newProjectionSchema(t *testing.T) (graphql.Schema, *recordingSource, ir.Schema) {
	t.Helper()
	s := parseSchema(t, projectionDSL)
	src := newRecordingSource(projectionRows())
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema, src, s
}

func newPlainProjectionSchema(t *testing.T) graphql.Schema {
	t.Helper()
	s := parseSchema(t, projectionDSL)
	src := &stubSource{rows: projectionRows()}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema
}

func runProjectionQuery(t *testing.T, schema graphql.Schema, query string) string {
	t.Helper()
	res := graphql.Do(graphql.Params{
		Schema:        schema,
		RequestString: query,
		Context:       context.Background(),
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
