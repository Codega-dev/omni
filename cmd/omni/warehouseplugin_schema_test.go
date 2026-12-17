package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
	"example.com/omni/internal/schemaops"
)

// warehouseSchemaIR builds the GraphQL-ready schema the server would
// converge: schema/*.dsl merged, plus the warehouse plugin's announced
// fragment.
func warehouseSchemaIR(t *testing.T) ir.Schema {
	t.Helper()
	files, err := schemaops.ReadSchemaDirFiles(filepath.Join("..", "..", "schema"))
	if err != nil {
		t.Fatalf("read schema dir: %v", err)
	}
	frags := make([]schemaops.Fragment, 0, len(files)+1)
	for _, f := range files {
		frags = append(frags, schemaops.Fragment{Name: f.Name, DSL: f.DSL})
	}
	warehouseDSL, err := os.ReadFile(filepath.Join("..", "..", "plugins", "warehouse", "warehouse.dsl"))
	if err != nil {
		t.Fatalf("read warehouse fragment: %v", err)
	}
	frags = append(frags, schemaops.Fragment{Name: "warehouse", DSL: string(warehouseDSL)})
	merged := schemaops.MergeSchemaFragments(frags[:len(frags)-1])
	s, err := pluginproto.ConvergeAnnouncedFragment(string(merged), "warehouse", string(warehouseDSL))
	if err != nil {
		t.Fatalf("converge warehouse fragment: %v", err)
	}
	return s
}

func TestWarehouseFragmentConverges(t *testing.T) {
	s := warehouseSchemaIR(t)
	for _, name := range []string{"MetricPoints", "WarehouseRuns"} {
		tbl, ok := s.Tables[name]
		if !ok {
			t.Fatalf("table %s missing from the converged schema", name)
		}
		if !tbl.Directives.Scoped {
			t.Errorf("table %s: Directives.Scoped = false", name)
		}
	}
	mp := s.Tables["MetricPoints"]
	if len(mp.Directives.CompositeUniques) != 1 {
		t.Fatalf("MetricPoints has %d composite uniques, want 1", len(mp.Directives.CompositeUniques))
	}
	wantUnique := []string{"dataset", "metric", "day", "customer", "product", "sample_type", "scanner", "region", "state", "country"}
	if !reflect.DeepEqual(mp.Directives.CompositeUniques[0], wantUnique) {
		t.Errorf("MetricPoints composite unique = %v, want %v", mp.Directives.CompositeUniques[0], wantUnique)
	}
	for _, name := range []string{"MetricPoints", "WarehouseRuns"} {
		f, ok := s.Tables[name].FieldsByName["group_id"]
		if !ok || f.References == nil || f.References.Table != "Groups" || f.References.Field != "id" {
			t.Errorf("table %s: group_id does not reference Groups.id", name)
		}
	}
	gqlSchema, err := engine.BuildGraphQLSchema(s, engine.NewPgxSource(nil), nil, nil)
	if err != nil {
		t.Fatalf("build GraphQL schema: %v", err)
	}
	q := gqlSchema.QueryType()
	for _, f := range []string{"metricPoints", "warehouseRuns"} {
		if _, ok := q.Fields()[f]; !ok {
			t.Errorf("query field %s missing; have %v", f, q.Fields())
		}
	}
}
