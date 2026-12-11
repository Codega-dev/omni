package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"
)

const enumNamesDSL = `
table Designs {
  id     uuid pk
  name   text sort
  kind   enum(page, widget, card)  filter
  rank   int  sort
}
`

func enumNamesSchema(t *testing.T) (graphql.Schema, *stubSource) {
	t.Helper()
	src := &stubSource{rows: map[string][]map[string]any{
		"Designs": {{"id": "d1", "name": "home", "kind": "page", "rank": 1}},
	}}
	sch, err := BuildGraphQLSchema(parseSchema(t, enumNamesDSL), src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return sch, src
}

func enumNamesDo(sch graphql.Schema, q string) *graphql.Result {
	return graphql.Do(graphql.Params{Schema: sch, RequestString: q, Context: context.Background()})
}

// A value enum is served under the value exactly as the schema writes it.
func TestEnumNames_QueryReturnsValueAsWritten(t *testing.T) {
	sch, _ := enumNamesSchema(t)
	res := enumNamesDo(sch, `{ designs { kind } }`)
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	out, _ := json.Marshal(res.Data)
	if string(out) != `{"designs":[{"kind":"page"}]}` {
		t.Errorf("data = %s, want kind page", out)
	}
}

func TestEnumNames_FilterAcceptsValueAndRefusesUpperCase(t *testing.T) {
	sch, _ := enumNamesSchema(t)
	for _, q := range []string{
		`{ designs(filter: {kind: {_eq: page}}) { id } }`,
		`{ designs(filter: {kind: {_neq: widget}}) { id } }`,
		`{ designs(filter: {kind: {_in: [page, card]}}) { id } }`,
		`{ designs(filter: {kind: {_nin: [widget]}}) { id } }`,
	} {
		if res := enumNamesDo(sch, q); len(res.Errors) > 0 {
			t.Errorf("%s: errors %v", q, res.Errors)
		}
	}
	for _, q := range []string{
		`{ designs(filter: {kind: {_eq: PAGE}}) { id } }`,
		`{ designs(filter: {kind: {_in: [PAGE]}}) { id } }`,
	} {
		res := enumNamesDo(sch, q)
		if len(res.Errors) == 0 {
			t.Errorf("%s: the old upper-case name was accepted", q)
		}
	}
}

func TestEnumNames_MutationInput(t *testing.T) {
	sch, src := enumNamesSchema(t)
	res := enumNamesDo(sch, `mutation { createDesigns(input: {name: "n", kind: widget, rank: 2}) { kind } }`)
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	out, _ := json.Marshal(res.Data)
	if !strings.Contains(string(out), `"kind":"widget"`) {
		t.Errorf("data = %s, want kind widget", out)
	}
	rows := src.rows["Designs"]
	if got := rows[len(rows)-1]["kind"]; got != "widget" {
		t.Errorf("stored kind = %v, want widget", got)
	}
	if res := enumNamesDo(sch, `mutation { createDesigns(input: {name: "n", kind: WIDGET, rank: 2}) { kind } }`); len(res.Errors) == 0 {
		t.Error("the old upper-case name was accepted in a mutation input")
	}
}

// The ORDER BY field enum names columns, not stored values, so it keeps
// its upper-case names.
func TestEnumNames_OrderEnumKeepsUpperCaseColumnNames(t *testing.T) {
	sch, _ := enumNamesSchema(t)
	if res := enumNamesDo(sch, `{ designs(orderBy: [{field: NAME, direction: ASC}]) { id } }`); len(res.Errors) > 0 {
		t.Errorf("upper-case column name refused: %v", res.Errors)
	}
	if res := enumNamesDo(sch, `{ designs(orderBy: [{field: name, direction: ASC}]) { id } }`); len(res.Errors) == 0 {
		t.Error("lower-case column name accepted by the ORDER BY enum")
	}
}

func TestEnumNames_ReservedValueIsASchemaError(t *testing.T) {
	for _, v := range []string{"true", "false", "null"} {
		s := parseSchema(t, "table Flags {\n  id uuid pk\n  state enum(on, "+v+")\n}\n")
		_, err := BuildGraphQLSchema(s, &stubSource{}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("enum value %q: err = %v, want a reserved-value schema error", v, err)
		}
	}
}
