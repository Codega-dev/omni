package engine

import (
	"github.com/graphql-go/graphql/language/ast"

	"example.com/omni/gen/ir"
)

// selectionSetsOf returns the non-nil selection set of every non-nil field AST.
func selectionSetsOf(asts []*ast.Field) []*ast.SelectionSet {
	out := make([]*ast.SelectionSet, 0, len(asts))
	for _, f := range asts {
		if f == nil || f.SelectionSet == nil {
			continue
		}
		out = append(out, f.SelectionSet)
	}
	return out
}

// childSelectionSets returns the non-nil selection set of every field node
// named name, under any alias, among the nodes immediateFieldNodes returns
// for each element of selSets.
func childSelectionSets(selSets []*ast.SelectionSet, fragments map[string]ast.Definition, name string) []*ast.SelectionSet {
	out := make([]*ast.SelectionSet, 0)
	for _, ss := range selSets {
		for _, f := range immediateFieldNodes(ss, fragments) {
			if f.Name.Value == name && f.SelectionSet != nil {
				out = append(out, f.SelectionSet)
			}
		}
	}
	return out
}

// selectedColumns returns the DSL name of every non-Hidden field of t whose
// fieldGQLName equals the name of a field node that immediateFieldNodes
// returns for some element of selSets.
func selectedColumns(t ir.TableDef, selSets []*ast.SelectionSet, fragments map[string]ast.Definition) map[string]bool {
	out := map[string]bool{}
	wanted := map[string]bool{}
	for _, ss := range selSets {
		for _, f := range immediateFieldNodes(ss, fragments) {
			wanted[f.Name.Value] = true
		}
	}
	for i := range t.Fields {
		f := &t.Fields[i]
		if f.Hidden {
			continue
		}
		if wanted[fieldGQLName(f.Name)] {
			out[f.Name] = true
		}
	}
	return out
}

// referencedColumns returns every References.Field of every field of every
// table in s whose References.Table equals table.
func referencedColumns(s ir.Schema, table string) map[string]bool {
	out := map[string]bool{}
	for _, name := range s.TableNames() {
		t := s.Tables[name]
		for i := range t.Fields {
			f := &t.Fields[i]
			if f.References != nil && f.References.Table == table {
				out[f.References.Field] = true
			}
		}
	}
	return out
}

// projectionFor returns projectedColumns of t applied to the union of the
// columns selected by selSets and the columns referenced by foreign keys.
func projectionFor(s ir.Schema, t ir.TableDef, selSets []*ast.SelectionSet, fragments map[string]ast.Definition) []string {
	selected := selectedColumns(t, selSets, fragments)
	for k := range referencedColumns(s, t.Name) {
		selected[k] = true
	}
	return projectedColumns(t, selected)
}
