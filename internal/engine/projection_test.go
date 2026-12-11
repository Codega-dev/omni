package engine

import (
	"reflect"
	"testing"

	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/parser"
)

func parseProjectionQuery(t *testing.T, q string) (*ast.SelectionSet, map[string]ast.Definition) {
	t.Helper()
	doc, err := parser.Parse(parser.ParseParams{Source: q})
	if err != nil {
		t.Fatalf("parser.Parse: %v", err)
	}
	var sel *ast.SelectionSet
	frags := map[string]ast.Definition{}
	for _, def := range doc.Definitions {
		switch d := def.(type) {
		case *ast.OperationDefinition:
			for _, s := range d.SelectionSet.Selections {
				if f, ok := s.(*ast.Field); ok && (f.Name.Value == "items" || f.Name.Value == "owners") {
					sel = f.SelectionSet
				}
			}
		case *ast.FragmentDefinition:
			frags[d.Name.Value] = d
		}
	}
	if sel == nil {
		t.Fatalf("no items/owners selection set in %s", q)
	}
	return sel, frags
}

func TestProjection_SelectedColumns(t *testing.T) {
	s := parseSchema(t, projectionDSL)
	items := s.Tables["Items"]

	check := func(q string, want map[string]bool) {
		sel, frags := parseProjectionQuery(t, q)
		got := selectedColumns(items, []*ast.SelectionSet{sel}, frags)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("query %s: got %v, want %v", q, got, want)
		}
	}

	check(`{ items { id qty } }`, map[string]bool{"id": true, "qty": true})
	check(`{ items { __typename n: note owner { name } } }`, map[string]bool{"note": true})
	check(`{ items { ... on Items { meta } } }`, map[string]bool{"meta": true})
	check(`query { items { ...F } } fragment F on Items { qty note }`, map[string]bool{"qty": true, "note": true})

	sel, frags := parseProjectionQuery(t, `{ items { a: owner { name } b: owner { bio } } }`)
	sets := childSelectionSets([]*ast.SelectionSet{sel}, frags, "owner")
	if len(sets) != 2 {
		t.Fatalf("childSelectionSets len = %d, want 2", len(sets))
	}
}

func TestProjection_ReferencedColumns(t *testing.T) {
	s := parseSchema(t, projectionDSL)
	owners := s.Tables["Owners"]

	got := referencedColumns(s, "Owners")
	want := map[string]bool{"id": true}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("referencedColumns Owners: got %v, want %v", got, want)
	}

	got2 := referencedColumns(s, "Items")
	if got2 == nil {
		t.Error("referencedColumns Items is nil")
	}
	if len(got2) != 0 {
		t.Errorf("referencedColumns Items: got %v, want empty", got2)
	}

	sel, frags := parseProjectionQuery(t, `{ owners { name } }`)
	got3 := projectionFor(s, owners, []*ast.SelectionSet{sel}, frags)
	want3 := []string{"id", "name"}
	if !reflect.DeepEqual(got3, want3) {
		t.Errorf("projectionFor: got %v, want %v", got3, want3)
	}
}
