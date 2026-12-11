package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"
)

const aggregateDSL = `
table Orders {
  id     uuid pk
  region text
  amount int
  status text
}
`

func newAggregateSchema(t *testing.T, rows []map[string]any) graphql.Schema {
	t.Helper()
	s := parseSchema(t, aggregateDSL)
	src := &stubSource{rows: map[string][]map[string]any{"Orders": rows}}
	hooks := NewHooks()
	RegisterBuiltinHooks(s, src, hooks)
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, hooks)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	return gqlSchema
}

func TestAggregate_Count(t *testing.T) {
	rows := []map[string]any{
		{"id": "o1", "region": "eu", "amount": 10, "status": "open"},
		{"id": "o2", "region": "us", "amount": 30, "status": "open"},
		{"id": "o3", "region": "eu", "amount": 20, "status": "closed"},
	}
	s := newAggregateSchema(t, rows)
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ ordersAggregate { aggregate { count } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if string(data) != `{"ordersAggregate":{"aggregate":{"count":3}}}` {
		t.Errorf("data = %s", data)
	}
}

func TestAggregate_SumAvgMinMax(t *testing.T) {
	rows := []map[string]any{
		{"id": "o1", "region": "eu", "amount": 10, "status": "open"},
		{"id": "o2", "region": "us", "amount": 30, "status": "open"},
		{"id": "o3", "region": "eu", "amount": 20, "status": "closed"},
	}
	s := newAggregateSchema(t, rows)
	res := graphql.Do(graphql.Params{
		Schema: s,
		RequestString: `{ ordersAggregate { aggregate {
			count
			sum { amount }
			avg { amount }
			min { amount }
			max { amount }
		} } }`,
		Context: context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	// sum=60, avg=20, min=10, max=30
	for _, want := range []string{`"count":3`, `"amount":60`, `"amount":20`, `"amount":10`, `"amount":30`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %s in %s", want, data)
		}
	}
}

func TestAggregate_RespectsFilter(t *testing.T) {
	rows := []map[string]any{
		{"id": "o1", "region": "eu", "amount": 10, "status": "open"},
		{"id": "o2", "region": "us", "amount": 30, "status": "open"},
		{"id": "o3", "region": "eu", "amount": 20, "status": "closed"},
	}
	s := newAggregateSchema(t, rows)
	res := graphql.Do(graphql.Params{
		Schema: s,
		RequestString: `{ ordersAggregate(filter: { region: { _eq: "eu" } }) {
			aggregate { count sum { amount } }
		} }`,
		Context: context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	// eu rows: o1 (10) + o3 (20) = 30
	for _, want := range []string{`"count":2`, `"amount":30`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("missing %s in %s", want, data)
		}
	}
}

func TestGroupedBy_ByRegion(t *testing.T) {
	rows := []map[string]any{
		{"id": "o1", "region": "eu", "amount": 10, "status": "open"},
		{"id": "o2", "region": "us", "amount": 30, "status": "open"},
		{"id": "o3", "region": "eu", "amount": 20, "status": "closed"},
	}
	s := newAggregateSchema(t, rows)
	res := graphql.Do(graphql.Params{
		Schema: s,
		RequestString: `{ ordersGroupedBy(by: [REGION]) {
			key { region }
			aggregate { count sum { amount } }
		} }`,
		Context: context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	data, _ := json.Marshal(res.Data)
	if !strings.Contains(string(data), `"region":"eu"`) || !strings.Contains(string(data), `"region":"us"`) {
		t.Errorf("expected eu and us groups, got %s", data)
	}
}

func TestBuildAggregate_SQL(t *testing.T) {
	s := parseSchema(t, aggregateDSL)
	tbl := s.Tables["Orders"]
	sql, keys, _ := BuildAggregate(tbl, []string{"amount"}, []string{"amount", "region"}, ListOptions{})
	if !strings.HasPrefix(sql, "SELECT COUNT(*), SUM(amount), AVG(amount), MIN(amount), MIN(region), MAX(amount), MAX(region) FROM orders") {
		t.Errorf("unexpected SQL: %s", sql)
	}
	if len(keys) != 7 || keys[0] != "count" {
		t.Errorf("keys = %v", keys)
	}
}

func TestBuildGroupBy_SQL(t *testing.T) {
	s := parseSchema(t, aggregateDSL)
	tbl := s.Tables["Orders"]
	sql, keys, _ := BuildGroupBy(tbl, []string{"region"}, []string{"amount"}, []string{"amount"}, ListOptions{})
	if !strings.HasPrefix(sql, "SELECT region, COUNT(*)") {
		t.Errorf("unexpected SQL: %s", sql)
	}
	if !strings.HasSuffix(sql, " GROUP BY region") {
		t.Errorf("missing GROUP BY: %s", sql)
	}
	if keys[0] != "region" || keys[1] != "count" {
		t.Errorf("keys = %v", keys)
	}

	// A Limit caps the number of groups — the distinct-values funnel uses
	// LIMIT cap+1 to detect "too many to list".
	capped, _, _ := BuildGroupBy(tbl, []string{"region"}, []string{"amount"}, []string{"amount"}, ListOptions{Limit: 201})
	if !strings.HasSuffix(capped, " GROUP BY region LIMIT 201") {
		t.Errorf("missing LIMIT: %s", capped)
	}
}

// Grouping on one column, capped by limit, is how a column-filter funnel
// fetches that column's distinct values (scope-aware via the resolver).
func TestGroupedBy_LimitCapsGroups(t *testing.T) {
	rows := []map[string]any{
		{"id": "o1", "region": "eu", "amount": 10, "status": "open"},
		{"id": "o2", "region": "us", "amount": 30, "status": "open"},
		{"id": "o3", "region": "ap", "amount": 20, "status": "closed"},
	}
	s := newAggregateSchema(t, rows)
	res := graphql.Do(graphql.Params{
		Schema:        s,
		RequestString: `{ ordersGroupedBy(by: [REGION], limit: 2) { key { region } } }`,
		Context:       context.Background(),
	})
	if len(res.Errors) > 0 {
		t.Fatalf("errors: %v", res.Errors)
	}
	groups, _ := res.Data.(map[string]any)["ordersGroupedBy"].([]any)
	if len(groups) != 2 {
		t.Errorf("limit: 2 should cap to 2 groups, got %d: %v", len(groups), res.Data)
	}
}
