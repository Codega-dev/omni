package migration

import (
	"context"
	"fmt"
	"testing"

	"example.com/omni/gen/ir"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// stubRows implements pgx.Rows. Every query returns the held rows in
// order; Scan writes the row's single value positionally.
type stubRows struct {
	rows [][]any
	i    int
}

func (r *stubRows) Close()                       {}
func (r *stubRows) Err() error                   { return nil }
func (r *stubRows) Conn() *pgx.Conn              { return nil }
func (r *stubRows) CommandTag() pgconn.CommandTag { return pgconn.CommandTag{} }
func (r *stubRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *stubRows) Next() bool {
	if r.i >= len(r.rows) {
		return false
	}
	return true
}
func (r *stubRows) Scan(dest ...any) error {
	row := r.rows[r.i]
	r.i++
	if len(dest) < len(row) {
		return fmt.Errorf("stubRows: %d dest for %d values", len(dest), len(row))
	}
	for i, v := range row {
		switch d := dest[i].(type) {
		case *any:
			*d = v
		case *uint32:
			if n, ok := v.(uint32); ok {
				*d = n
			} else {
				return fmt.Errorf("stubRows: want uint32, got %T", v)
			}
		case *string:
			if s, ok := v.(string); ok {
				*d = s
			} else {
				return fmt.Errorf("stubRows: want string, got %T", v)
			}
		case *bool:
			if b, ok := v.(bool); ok {
				*d = b
			} else {
				return fmt.Errorf("stubRows: want bool, got %T", v)
			}
		case *[]string:
			if s, ok := v.([]string); ok {
				*d = s
			} else {
				return fmt.Errorf("stubRows: want []string, got %T", v)
			}
		case *int64:
			if n, ok := v.(int64); ok {
				*d = n
			} else {
				return fmt.Errorf("stubRows: want int64, got %T", v)
			}
		default:
			return fmt.Errorf("stubRows: unsupported dest type %T", dest[i])
		}
	}
	return nil
}
func (r *stubRows) Values() ([]any, error) {
	if r.i >= len(r.rows) {
		return nil, nil
	}
	row := r.rows[r.i]
	r.i++
	return row, nil
}
func (r *stubRows) RawValues() [][]byte {
	if r.i >= len(r.rows) {
		return nil
	}
	row := r.rows[r.i]
	r.i++
	out := make([][]byte, 0, len(row))
	for range row {
		out = append(out, nil)
	}
	return out
}

// stubRow implements pgx.Row over a single held value or error.
type stubRow struct {
	val any
	err error
}

func (r *stubRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return (&stubRows{rows: [][]any{{r.val}}}).Scan(dest...)
}

// stubConn is the PGConn used by the Plan tests. Its table rows drive
// Introspect (DDL-free / fresh / pending-column-rename states); the
// rowCounts map feeds each rename's CountSQL with its live count, keyed
// by the exact CountSQL string, and countErr makes every count query
// fail.
type stubConn struct {
	tables    [][]any
	countErr  error
	rowCounts map[string]int64
}

// countsFromOps keys each unfiltered RenameRows op's CountSQL to n.
func countsFromOps(ops []Op, n int64) map[string]int64 {
	out := make(map[string]int64, len(ops))
	for _, op := range ops {
		if rr, ok := op.(RenameRows); ok {
			out[rr.CountSQL()] = n
		}
	}
	return out
}

// countsByIndex keys the i-th unfiltered RenameRows op's CountSQL to
// values[i], in DSL order.
func countsByIndex(ops []Op, values ...int64) map[string]int64 {
	out := make(map[string]int64, len(values))
	i := 0
	for _, op := range ops {
		if rr, ok := op.(RenameRows); ok {
			if i < len(values) {
				out[rr.CountSQL()] = values[i]
			}
			i++
		}
	}
	return out
}

func (c *stubConn) Query(_ context.Context, _ string, args ...any) (pgx.Rows, error) {
	// listTables is the only Introspect query that passes no args;
	// every per-table query (columns, indexes, fks, checks) passes the
	// table's oid and is expected to return no rows in these tests.
	if len(args) == 0 {
		return &stubRows{rows: c.tables}, nil
	}
	return &stubRows{}, nil
}
func (c *stubConn) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	// The count query passes no args; the PK introspection query
	// passes the table oid. Only the arg-less query is a rename count.
	if len(args) == 0 {
		if c.countErr != nil {
			return &stubRow{err: c.countErr}
		}
		if n, ok := c.rowCounts[sql]; ok {
			return &stubRow{val: n}
		}
		return &stubRow{val: int64(0)}
	}
	// PK introspection: no primary key on these test tables.
	return &stubRow{err: pgx.ErrNoRows}
}
func (c *stubConn) Exec(_ context.Context, _ string, _ ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

// fieldless is a TableDef with no columns, so BuildDesired emits a
// shape that matches an introspected empty table — a DDL-free state.
func fieldless() []ir.FieldDef { return nil }

// renameIR builds an ir.Schema holding one rename block plus the named
// table (field-less, so the live database needs no DDL) so RenameOps
// resolves the physical name.
func renameIR(table string, match, set []ir.RenameAssign) ir.Schema {
	return ir.Schema{
		Tables: map[string]ir.TableDef{
			table: {Name: table, Fields: fieldless()},
		},
		Renames: []ir.RenameDef{{
			Table: table,
			Match: match,
			Set:   set,
		}},
	}
}

// tableRefRows is the single row listTables returns for one table:
// oid, relname, relkind='p'.
func tableRefRows(name string) [][]any {
	return [][]any{{uint32(1), name, false}}
}

func findRename(ops []Op) (RenameRows, bool) {
	for _, op := range ops {
		if rr, ok := op.(RenameRows); ok {
			return rr, true
		}
	}
	return RenameRows{}, false
}

// TestPlanConvergedReturnsNoRename: a live database whose rows already
// carry the set values has live count zero for the rename, so Plan
// emits no rename op.
func TestPlanConvergedReturnsNoRename(t *testing.T) {
	ctx := context.Background()
	schema := renameIR("Widgets",
		[]ir.RenameAssign{{Column: "name", Value: "a"}},
		[]ir.RenameAssign{{Column: "name", Value: "b"}},
	)
	conn := &stubConn{
		tables:    tableRefRows("widgets"),
		rowCounts: countsFromOps(RenameOps(schema), 0),
	}
	ops, err := Plan(ctx, conn, schema, PlanOptions{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if _, ok := findRename(ops); ok {
		t.Fatalf("converged database: Plan emitted a rename op, want none")
	}
}

// TestPlanMatchingRowsCounted: a live database with rows matching the
// rename's WHERE keeps the rename op, Counted true, Rows equal to the
// stub count.
func TestPlanMatchingRowsCounted(t *testing.T) {
	ctx := context.Background()
	schema := renameIR("Widgets",
		[]ir.RenameAssign{{Column: "name", Value: "a"}},
		[]ir.RenameAssign{{Column: "name", Value: "b"}},
	)
	conn := &stubConn{
		tables:    tableRefRows("widgets"),
		rowCounts: countsFromOps(RenameOps(schema), 7),
	}
	ops, err := Plan(ctx, conn, schema, PlanOptions{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	rr, ok := findRename(ops)
	if !ok {
		t.Fatalf("Plan emitted no rename op; want one")
	}
	if !rr.Counted {
		t.Fatalf("rename not counted")
	}
	if rr.Rows != 7 {
		t.Fatalf("rename.Rows = %d; want 7", rr.Rows)
	}
}

// TestPlanChainKeepsSecondViaMaxForwarding: an `a to b` then `b to c`
// chain never loses the second rename even when its live count is
// zero, because the first feeds it and its counted Rows carry
// forward (effective = max feeder Rows).
func TestPlanChainKeepsSecondViaMaxForwarding(t *testing.T) {
	ctx := context.Background()
	// Two blocks in DSL order: a→b, then b→c. RenameOps emits them in
	// that order; the second's live count is zero.
	schema := ir.Schema{
		Tables: map[string]ir.TableDef{
			"Widgets": {Name: "Widgets", Fields: fieldless()},
		},
		Renames: []ir.RenameDef{
			{
				Table: "Widgets",
				Match: []ir.RenameAssign{{Column: "name", Value: "a"}},
				Set:   []ir.RenameAssign{{Column: "name", Value: "b"}},
			},
			{
				Table: "Widgets",
				Match: []ir.RenameAssign{{Column: "name", Value: "b"}},
				Set:   []ir.RenameAssign{{Column: "name", Value: "c"}},
			},
		},
	}
	// Live counts: first rename a→b counts 5 rows; second b→c counts
	// 0 live rows (its WHERE name='b' matches nothing yet).
	rawOps := RenameOps(schema)
	conn := &stubConn{
		tables:    tableRefRows("widgets"),
		rowCounts: countsByIndex(rawOps, 5, 0),
	}
	ops, err := Plan(ctx, conn, schema, PlanOptions{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	renames := []RenameRows{}
	for _, op := range ops {
		if rr, ok := op.(RenameRows); ok {
			renames = append(renames, rr)
		}
	}
	if len(renames) != 2 {
		t.Fatalf("Plan emitted %d rename ops; want 2 (chain keeps both)", len(renames))
	}
	second := renames[1]
	if !second.Counted {
		t.Fatalf("second rename not counted")
	}
	if second.Rows != 5 {
		t.Fatalf("second rename.Rows = %d; want 5 (max feeder forwarding)", second.Rows)
	}
}

// TestPlanTwoFeedersUseMaxNotSum: two kept counted priors that both feed
// the next rename combine as a maximum, not a sum.
func TestPlanTwoFeedersUseMaxNotSum(t *testing.T) {
	ctx := context.Background()
	// Three renames on one table: a→b, d→b, then b→c. The third
	// (b→c) matches name='b', which both prior renames' SET carry, so
	// both feed it. Live counts: a→b=5, d→b=3, b→c=0. The third's
	// effective count must be max(5,3)=5, not the sum 8.
	schema := ir.Schema{
		Tables: map[string]ir.TableDef{
			"Widgets": {Name: "Widgets", Fields: fieldless()},
		},
		Renames: []ir.RenameDef{
			{
				Table: "Widgets",
				Match: []ir.RenameAssign{{Column: "name", Value: "a"}},
				Set:   []ir.RenameAssign{{Column: "name", Value: "b"}},
			},
			{
				Table: "Widgets",
				Match: []ir.RenameAssign{{Column: "name", Value: "d"}},
				Set:   []ir.RenameAssign{{Column: "name", Value: "b"}},
			},
			{
				Table: "Widgets",
				Match: []ir.RenameAssign{{Column: "name", Value: "b"}},
				Set:   []ir.RenameAssign{{Column: "name", Value: "c"}},
			},
		},
	}
	rawOps := RenameOps(schema)
	conn := &stubConn{
		tables:    tableRefRows("widgets"),
		rowCounts: countsByIndex(rawOps, 5, 3, 0),
	}
	ops, err := Plan(ctx, conn, schema, PlanOptions{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	renames := []RenameRows{}
	for _, op := range ops {
		if rr, ok := op.(RenameRows); ok {
			renames = append(renames, rr)
		}
	}
	// The b→c rename is last. Its live count is 0 but two feeders
	// (a→b, d→b) both carry it; effective = max, not sum.
	if len(renames) != 3 {
		t.Fatalf("Plan emitted %d rename ops; want 3", len(renames))
	}
	last := renames[len(renames)-1]
	if !last.Counted {
		t.Fatalf("third rename not counted")
	}
	if last.Rows != 5 {
		t.Fatalf("third rename.Rows = %d; want 5 (max of 5 and 3, not sum 8)", last.Rows)
	}
}

// TestPlanCountErrorKeepsRenameUncounted: a count query error leaves the
// rename uncounted (Counted false, no row suffix) and never fails the
// plan.
func TestPlanCountErrorKeepsRenameUncounted(t *testing.T) {
	ctx := context.Background()
	schema := renameIR("Widgets",
		[]ir.RenameAssign{{Column: "name", Value: "a"}},
		[]ir.RenameAssign{{Column: "name", Value: "b"}},
	)
	conn := &stubConn{
		tables:   tableRefRows("widgets"),
		countErr: fmt.Errorf("count query failed"),
	}
	ops, err := Plan(ctx, conn, schema, PlanOptions{})
	if err != nil {
		t.Fatalf("Plan failed on count error; want no error: %v", err)
	}
	rr, ok := findRename(ops)
	if !ok {
		t.Fatalf("Plan emitted no rename op; want one kept uncounted")
	}
	if rr.Counted {
		t.Fatalf("rename is counted; want uncounted after count error")
	}
	if rr.Rows != 0 {
		t.Fatalf("rename.Rows = %d; want 0 when uncounted", rr.Rows)
	}
}

// TestPlanStillEmitsDDL: Plan emits DDL the same way it always has —
// a fresh database with no tables yields a CreateTable, and no rename
// op. The settled-rename filter does not swallow DDL.
func TestPlanStillEmitsDDL(t *testing.T) {
	ctx := context.Background()
	schema := ir.Schema{
		Tables: map[string]ir.TableDef{
			"NewTable": {Name: "NewTable", Fields: []ir.FieldDef{{Name: "id", Type: ir.FieldType{Base: "uuid"}, PrimaryKey: true}}},
		},
	}
	conn := &stubConn{tables: nil} // no tables → fresh database
	ops, err := Plan(ctx, conn, schema, PlanOptions{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	foundDDL := false
	foundRename := false
	for _, op := range ops {
		if _, ok := op.(CreateTable); ok {
			foundDDL = true
		}
		if _, ok := op.(RenameRows); ok {
			foundRename = true
		}
	}
	if !foundDDL {
		t.Fatalf("Plan emitted no CreateTable; want DDL for fresh table")
	}
	if foundRename {
		t.Fatalf("Plan emitted a rename op; want none for a schema with no renames")
	}
}
