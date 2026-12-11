//go:build integration

package engine

import (
	"context"
	"fmt"
	"testing"

	"example.com/omni/gen/parser"
)

const partitionIntegrationDSL = `
table Parents {
  id uuid pk
  name text
}

table Children {
  id uuid pk
  parent_id uuid ->Parents.id
  pos int
}
`

// TestIntegration_PartitionPerParentCounts proves the window form returns
// per-parent counts: with limit 2 and three parents holding 5, 1 and 0
// children the result holds 2, 1 and 0 rows.
func TestIntegration_PartitionPerParentCounts(t *testing.T) {
	h := newHarness(t, partitionIntegrationDSL)
	ctx := context.Background()
	p1, p2, p3 := "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222", "33333333-3333-3333-3333-333333333333"
	for _, q := range []string{
		fmt.Sprintf(`INSERT INTO parents (id, name) VALUES ('%s','p1'), ('%s','p2'), ('%s','p3')`, p1, p2, p3),
		fmt.Sprintf(`INSERT INTO children (id, parent_id, pos) VALUES
      ('a0000000-0000-0000-0000-000000000001','%s',1),
      ('a0000000-0000-0000-0000-000000000002','%s',2),
      ('a0000000-0000-0000-0000-000000000003','%s',3),
      ('a0000000-0000-0000-0000-000000000004','%s',4),
      ('a0000000-0000-0000-0000-000000000005','%s',5)`, p1, p1, p1, p1, p1),
		fmt.Sprintf(`INSERT INTO children (id, parent_id, pos) VALUES ('b0000000-0000-0000-0000-000000000001','%s',1)`, p2),
	} {
		if _, err := h.pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	s, err := parser.Parse("test.dsl", []byte(partitionIntegrationDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	child := s.Tables["Children"]
	src := NewPgxSource(h.pool)

	// No orderBy: primary-key order, 2 per parent.
	rows, err := src.List(ctx, child, []string{"id", "parent_id", "pos"}, ListOptions{
		Predicate:      &Predicate{Op: OpIn, Column: "parent_id", Value: []any{p1, p2, p3}},
		PartitionBy:    "parent_id",
		PartitionLimit: 2,
	})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	counts := map[string]int{}
	for _, r := range rows {
		counts[fmt.Sprint(r["parent_id"])]++
	}
	if counts[p1] != 2 || counts[p2] != 1 || counts[p3] != 0 {
		t.Fatalf("counts = %v, want p1=2 p2=1 p3 absent/0", counts)
	}

	// With orderBy pos DESC: p1 keeps pos 5 and 4.
	rows, err = src.List(ctx, child, []string{"id", "parent_id", "pos"}, ListOptions{
		Predicate:      &Predicate{Op: OpIn, Column: "parent_id", Value: []any{p1, p2}},
		OrderBy:        []OrderClause{{Column: "pos", Desc: true}},
		PartitionBy:    "parent_id",
		PartitionLimit: 2,
		Limit:          1,
	})
	if err != nil {
		t.Fatalf("List ordered: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("ordered rows = %d, want 3 (whole-query LIMIT must not apply)", len(rows))
	}
	var p1pos []int32
	for _, r := range rows {
		if fmt.Sprint(r["parent_id"]) == p1 {
			switch v := r["pos"].(type) {
			case int32:
				p1pos = append(p1pos, v)
			case int64:
				p1pos = append(p1pos, int32(v))
			case int:
				p1pos = append(p1pos, int32(v))
			}
		}
	}
	if len(p1pos) != 2 || p1pos[0] != 5 || p1pos[1] != 4 {
		t.Fatalf("p1 pos = %v, want [5 4]", p1pos)
	}
}
