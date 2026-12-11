package engine

import (
	"reflect"
	"testing"

	"example.com/omni/gen/ir"
)

// TestProjectedColumns pins the multi-row projection rule: the primary
// key, foreign keys and narrow columns are always fetched, wide
// columns (text, jsonb, vector) only when named in selected. Names
// come back in DSL declaration order, and a nil selected is valid.
func TestProjectedColumns(t *testing.T) {
	proj := ir.TableDef{
		Name: "Proj",
		Fields: []ir.FieldDef{
			{Name: "id", Type: ir.FieldType{Base: "uuid"}, PrimaryKey: true},
			{Name: "ref", Type: ir.FieldType{Base: "text"}, References: &ir.Reference{Table: "Others", Field: "id"}},
			{Name: "n", Type: ir.FieldType{Base: "int"}},
			{Name: "e", Type: ir.FieldType{Base: "enum"}},
			{Name: "t", Type: ir.FieldType{Base: "text"}},
			{Name: "j", Type: ir.FieldType{Base: "jsonb"}},
			{Name: "v", Type: ir.FieldType{Base: "vector"}},
		},
	}
	cases := []struct {
		name     string
		selected map[string]bool
		want     []string
	}{
		{"nil selected", nil, []string{"id", "ref", "n", "e"}},
		{"selected j", map[string]bool{"j": true}, []string{"id", "ref", "n", "e", "j"}},
		{"selected t, v and n", map[string]bool{"t": true, "v": true, "n": true}, []string{"id", "ref", "n", "e", "t", "v"}},
	}
	for _, c := range cases {
		got := projectedColumns(proj, c.selected)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: projectedColumns = %v, want %v", c.name, got, c.want)
		}
	}
	for _, base := range []string{"text", "jsonb", "vector"} {
		if !isWideBase(base) {
			t.Errorf("isWideBase(%q) = false, want true", base)
		}
	}
	for _, base := range []string{"uuid", "int", "enum", "ltree", "timestamptz"} {
		if isWideBase(base) {
			t.Errorf("isWideBase(%q) = true, want false", base)
		}
	}
}
