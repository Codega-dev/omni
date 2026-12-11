package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
)

// allScalarSelection returns the GraphQL name of every non-Hidden field
// of t in declaration order, joined by single spaces: the selection set
// that asks for every scalar column of the table.
func allScalarSelection(t ir.TableDef) string {
	names := make([]string, 0, len(t.Fields))
	for _, f := range t.Fields {
		if f.Hidden {
			continue
		}
		names = append(names, fieldGQLName(f.Name))
	}
	return strings.Join(names, " ")
}

// projectionIDs runs query as ctx against schema and returns the sorted
// fmt.Sprint of each listed element's "id". It fails the test on any
// GraphQL error or a malformed result.
func projectionIDs(t *testing.T, schema graphql.Schema, ctx context.Context, query, listKey string) []string {
	t.Helper()
	res := graphql.Do(graphql.Params{Schema: schema, RequestString: query, Context: ctx})
	if len(res.Errors) > 0 {
		t.Fatalf("graphql.Do %s: %v", query, res.Errors)
	}
	data, ok := res.Data.(map[string]any)
	if !ok {
		t.Fatalf("graphql.Do %s: data is %T", query, res.Data)
	}
	list, ok := data[listKey].([]any)
	if !ok {
		t.Fatalf("graphql.Do %s: field %q is %T", query, listKey, data[listKey])
	}
	ids := make([]string, 0, len(list))
	for _, el := range list {
		row, ok := el.(map[string]any)
		if !ok {
			t.Fatalf("graphql.Do %s: element is %T", query, el)
		}
		ids = append(ids, fmt.Sprint(row["id"]))
	}
	sort.Strings(ids)
	return ids
}