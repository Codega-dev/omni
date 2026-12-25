package engine

import (
	"errors"

	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/parser"
	"github.com/graphql-go/graphql/language/source"
)

// errAccessInSubscription is returned when _access is selected in a
// subscription: payloads are fanned out once per event, not resolved
// per subscriber, so _access cannot answer for the subscriber there.
var errAccessInSubscription = errors.New("engine: _access is not available in subscription payloads — re-read the row with a query to ask what the subscriber may change")

// subscriptionSelectsAccess reports whether the selected operation (or
// every operation, when operationName is empty) selects _access
// anywhere in its selection sets, including through fragments.
func subscriptionSelectsAccess(query, operationName string) bool {
	src := source.NewSource(&source.Source{Body: []byte(query), Name: "GraphQL request"})
	doc, err := parser.Parse(parser.ParseParams{Source: src})
	if err != nil {
		return false
	}
	fragments := map[string]*ast.FragmentDefinition{}
	for _, def := range doc.Definitions {
		if fd, ok := def.(*ast.FragmentDefinition); ok {
			fragments[fd.Name.Value] = fd
		}
	}
	for _, def := range doc.Definitions {
		op, ok := def.(*ast.OperationDefinition)
		if !ok || op.Operation != ast.OperationTypeSubscription {
			continue
		}
		if operationName != "" && (op.Name == nil || op.Name.Value != operationName) {
			continue
		}
		if selectionSetSelectsAccess(op.SelectionSet, fragments, map[string]bool{}) {
			return true
		}
	}
	return false
}

func selectionSetSelectsAccess(selSet *ast.SelectionSet, fragments map[string]*ast.FragmentDefinition, seen map[string]bool) bool {
	if selSet == nil {
		return false
	}
	for _, sel := range selSet.Selections {
		switch s := sel.(type) {
		case *ast.Field:
			if s.Name.Value == "_access" {
				return true
			}
			if selectionSetSelectsAccess(s.SelectionSet, fragments, seen) {
				return true
			}
		case *ast.InlineFragment:
			if selectionSetSelectsAccess(s.SelectionSet, fragments, seen) {
				return true
			}
		case *ast.FragmentSpread:
			if seen[s.Name.Value] {
				continue
			}
			seen[s.Name.Value] = true
			if fd, ok := fragments[s.Name.Value]; ok && selectionSetSelectsAccess(fd.SelectionSet, fragments, seen) {
				return true
			}
		}
	}
	return false
}
