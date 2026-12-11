package engine

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

// table parses a small DSL and returns the named table. Test helper.
func table(t *testing.T, dsl, name string) ir.TableDef {
	t.Helper()
	s, err := parser.Parse("t.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parser.Parse: %v", err)
	}
	def, ok := s.Tables[name]
	if !ok {
		t.Fatalf("table %q missing from parsed schema", name)
	}
	return def
}

const personsDSL = `
table Persons {
  id uuid pk
  name text
  age int
}
`

func TestBuildSelectAll(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	got := BuildSelectAll(persons, []string{"id", "name"})
	want := "SELECT id, name FROM persons"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestBuildSelect_WithFilterOrderLimit(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args := BuildSelect(persons, []string{"id", "name"}, ListOptions{
		Filter:  map[string]any{"name": "Ada"},
		OrderBy: []OrderClause{{Column: "age", Desc: true}, {Column: "name"}},
		Limit:   10,
		Offset:  20,
	})
	const want = "SELECT id, name FROM persons WHERE name = $1 ORDER BY age DESC, name ASC LIMIT 10 OFFSET 20"
	if sql != want {
		t.Errorf("sql = %q\nwant   %q", sql, want)
	}
	if !reflect.DeepEqual(args, []any{"Ada"}) {
		t.Errorf("args = %v", args)
	}
}

// PathFilters emit Postgres ltree operators next to any equality
// filters; the placeholder numbers stay contiguous so pgx's prepared-
// statement plan keeps a single arg slot per WHERE entry.
func TestBuildSelect_LtreePathFilters(t *testing.T) {
	const dsl = `
table Tickets {
  id uuid pk
  path ltree
  title text
}
`
	tickets := table(t, dsl, "Tickets")
	sql, args := BuildSelect(tickets, []string{"id", "path"}, ListOptions{
		Filter: map[string]any{"title": "ship"},
		PathFilters: []PathFilter{
			{Column: "path", Op: PathDescendantOf, Path: "alpha"},
		},
	})
	const want = "SELECT id, path FROM tickets WHERE title = $1 AND path <@ $2::ltree"
	if sql != want {
		t.Errorf("descendant sql = %q\nwant            %q", sql, want)
	}
	if !reflect.DeepEqual(args, []any{"ship", "alpha"}) {
		t.Errorf("args = %v", args)
	}

	// Ancestor-of without an equality filter — WHERE still opens.
	sql2, args2 := BuildSelect(tickets, []string{"id", "path"}, ListOptions{
		PathFilters: []PathFilter{
			{Column: "path", Op: PathAncestorOf, Path: "alpha.beta"},
		},
	})
	const want2 = "SELECT id, path FROM tickets WHERE path @> $1::ltree"
	if sql2 != want2 {
		t.Errorf("ancestor sql = %q\nwant          %q", sql2, want2)
	}
	if !reflect.DeepEqual(args2, []any{"alpha.beta"}) {
		t.Errorf("args2 = %v", args2)
	}
}

func TestBuildSelectByID(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args, err := BuildSelectByID(persons, []string{"id", "name"}, "abc")
	if err != nil {
		t.Fatalf("BuildSelectByID: %v", err)
	}
	if sql != "SELECT id, name FROM persons WHERE id = $1" {
		t.Errorf("sql = %q", sql)
	}
	if !reflect.DeepEqual(args, []any{"abc"}) {
		t.Errorf("args = %v", args)
	}
}

func TestBuildSelectByForeignKey(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	got := BuildSelectByForeignKey(persons, []string{"id"}, "owner_id", "u1")
	want := "SELECT id FROM persons WHERE owner_id = $1"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestBuildInsert(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args, err := BuildInsert(persons,
		map[string]any{"name": "Ada", "age": 36},
		[]string{"id", "name", "age"})
	if err != nil {
		t.Fatalf("BuildInsert: %v", err)
	}
	// Map key order isn't stable in Go, so the builder sorts the
	// column list deterministically. age < name alphabetically.
	const wantSQL = "INSERT INTO persons (age, name) VALUES ($1, $2) RETURNING id, name, age"
	if sql != wantSQL {
		t.Errorf("sql = %q\nwant   %q", sql, wantSQL)
	}
	if !reflect.DeepEqual(args, []any{36, "Ada"}) {
		t.Errorf("args = %v", args)
	}
}

// TestBuildInsert_EmptyDefaults: an insert with no provided columns
// emits `DEFAULT VALUES`, which is valid SQL when every column has a
// default or is nullable. Postgres surfaces the actual missing-value
// error at execution time, not at build time.
func TestBuildInsert_EmptyDefaults(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args, err := BuildInsert(persons, nil, []string{"id"})
	if err != nil {
		t.Fatalf("BuildInsert: %v", err)
	}
	if sql != "INSERT INTO persons DEFAULT VALUES RETURNING id" {
		t.Errorf("sql = %q", sql)
	}
	if len(args) != 0 {
		t.Errorf("args = %v, want empty", args)
	}
}

func TestBuildUpdate(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args, err := BuildUpdate(persons, "p1",
		map[string]any{"name": "Grace"},
		[]string{"id", "name"})
	if err != nil {
		t.Fatalf("BuildUpdate: %v", err)
	}
	const wantSQL = "UPDATE persons SET name = $1 WHERE id = $2 RETURNING id, name"
	if sql != wantSQL {
		t.Errorf("sql = %q\nwant   %q", sql, wantSQL)
	}
	if !reflect.DeepEqual(args, []any{"Grace", "p1"}) {
		t.Errorf("args = %v", args)
	}
}

func TestBuildUpdateChecked(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args, err := BuildUpdateChecked(persons, "p1",
		map[string]any{"name": "Grace"},
		[]string{"id", "name"}, "state_id", "st-old")
	if err != nil {
		t.Fatalf("BuildUpdateChecked: %v", err)
	}
	const wantSQL = "UPDATE persons SET name = $1 WHERE id = $2 AND state_id = $3 RETURNING id, name"
	if sql != wantSQL {
		t.Errorf("sql = %q\nwant   %q", sql, wantSQL)
	}
	if !reflect.DeepEqual(args, []any{"Grace", "p1", "st-old"}) {
		t.Errorf("args = %v", args)
	}
	if _, _, err := BuildUpdateChecked(persons, "p1", map[string]any{}, []string{"id"}, "state_id", "x"); err == nil {
		t.Error("empty values must be an error")
	}
	if _, _, err := BuildUpdateChecked(persons, "p1", map[string]any{"name": "G"}, []string{"id"}, "", "x"); err == nil {
		t.Error("empty check column must be an error")
	}
}

func TestBuildUpdateMatching(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args, err := BuildUpdateMatching(persons, "p1",
		map[string]any{"name": "Grace"},
		[]string{"id", "name"}, map[string]any{"age": 3})
	if err != nil {
		t.Fatalf("BuildUpdateMatching: %v", err)
	}
	const wantSQL = "UPDATE persons SET name = $1 WHERE id = $2 AND age = $3 RETURNING id, name"
	if sql != wantSQL {
		t.Errorf("sql = %q\nwant   %q", sql, wantSQL)
	}
	if !reflect.DeepEqual(args, []any{"Grace", "p1", 3}) {
		t.Errorf("args = %v", args)
	}

	// A nil match value emits IS NULL and takes no argument.
	sql, args, err = BuildUpdateMatching(persons, "p1",
		map[string]any{"name": "Grace"},
		[]string{"id", "name"}, map[string]any{"age": nil})
	if err != nil {
		t.Fatalf("BuildUpdateMatching null: %v", err)
	}
	const wantNullSQL = "UPDATE persons SET name = $1 WHERE id = $2 AND age IS NULL RETURNING id, name"
	if sql != wantNullSQL {
		t.Errorf("sql = %q\nwant   %q", sql, wantNullSQL)
	}
	if !reflect.DeepEqual(args, []any{"Grace", "p1"}) {
		t.Errorf("args = %v", args)
	}

	// Two match columns are emitted in sorted order.
	sql, args, err = BuildUpdateMatching(persons, "p1",
		map[string]any{"name": "Grace"},
		[]string{"id", "name"}, map[string]any{"name": "Old", "age": 3})
	if err != nil {
		t.Fatalf("BuildUpdateMatching sorted: %v", err)
	}
	const wantSortedSQL = "UPDATE persons SET name = $1 WHERE id = $2 AND age = $3 AND name = $4 RETURNING id, name"
	if sql != wantSortedSQL {
		t.Errorf("sql = %q\nwant   %q", sql, wantSortedSQL)
	}
	if !reflect.DeepEqual(args, []any{"Grace", "p1", 3, "Old"}) {
		t.Errorf("args = %v", args)
	}

	if _, _, err := BuildUpdateMatching(persons, "p1", map[string]any{}, []string{"id"}, map[string]any{"age": 3}); err == nil {
		t.Error("empty values must be an error")
	}
	if _, _, err := BuildUpdateMatching(persons, "p1", map[string]any{"name": "G"}, []string{"id"}, map[string]any{}); err == nil {
		t.Error("empty match must be an error")
	}
}

func TestBuildDelete(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args, err := BuildDelete(persons, "p1")
	if err != nil {
		t.Fatalf("BuildDelete: %v", err)
	}
	if sql != "DELETE FROM persons WHERE id = $1" {
		t.Errorf("sql = %q", sql)
	}
	if !reflect.DeepEqual(args, []any{"p1"}) {
		t.Errorf("args = %v", args)
	}
}

func TestPrimaryKeyColumn(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	if got := PrimaryKeyColumn(persons); got != "id" {
		t.Errorf("PrimaryKeyColumn = %q, want %q", got, "id")
	}
}

func TestAllColumns_PreservesDSLOrder(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	want := []string{"id", "name", "age"}
	if got := AllColumns(persons); !reflect.DeepEqual(got, want) {
		t.Errorf("AllColumns = %v, want %v", got, want)
	}
}

// TestBuildSelect_Baseline confirms that a zero ListOptions produces a
// bare SELECT — no WHERE, no ORDER BY, no LIMIT, no OFFSET, no args.
func TestBuildSelect_Baseline(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args := BuildSelect(persons, []string{"id", "name", "age"}, ListOptions{})
	if sql != "SELECT id, name, age FROM persons" {
		t.Errorf("sql = %q", sql)
	}
	if len(args) != 0 {
		t.Errorf("args = %v, want empty", args)
	}
}

// TestBuildSelect_MultiColumnFilter verifies AND'd predicates and
// stable placeholder ordering keyed off the alphabetically-sorted
// column names.
func TestBuildSelect_MultiColumnFilter(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args := BuildSelect(persons, []string{"id"}, ListOptions{
		Filter: map[string]any{"name": "Ada", "age": 36},
	})
	const want = "SELECT id FROM persons WHERE age = $1 AND name = $2"
	if sql != want {
		t.Errorf("sql = %q\nwant   %q", sql, want)
	}
	if !reflect.DeepEqual(args, []any{36, "Ada"}) {
		t.Errorf("args = %v", args)
	}
}

// TestBuildSelect_OrderByOnly omits filter and limit — proves clauses
// are independently optional.
func TestBuildSelect_OrderByOnly(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args := BuildSelect(persons, []string{"id"}, ListOptions{
		OrderBy: []OrderClause{{Column: "name"}},
	})
	if sql != "SELECT id FROM persons ORDER BY name ASC" {
		t.Errorf("sql = %q", sql)
	}
	if len(args) != 0 {
		t.Errorf("args = %v", args)
	}
}

// TestBuildSelect_LimitOnly confirms LIMIT without OFFSET works and
// negative/zero limit is treated as no limit.
func TestBuildSelect_LimitOnly(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, _ := BuildSelect(persons, []string{"id"}, ListOptions{Limit: 5})
	if sql != "SELECT id FROM persons LIMIT 5" {
		t.Errorf("limit-only sql = %q", sql)
	}
	sql2, _ := BuildSelect(persons, []string{"id"}, ListOptions{Limit: 0})
	if sql2 != "SELECT id FROM persons" {
		t.Errorf("limit-zero sql = %q, expected no LIMIT clause", sql2)
	}
	sql3, _ := BuildSelect(persons, []string{"id"}, ListOptions{Limit: -1})
	if sql3 != "SELECT id FROM persons" {
		t.Errorf("limit-negative sql = %q, expected no LIMIT clause", sql3)
	}
}

// TestBuildSelect_OffsetOnly confirms OFFSET without LIMIT.
func TestBuildSelect_OffsetOnly(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, _ := BuildSelect(persons, []string{"id"}, ListOptions{Offset: 10})
	if sql != "SELECT id FROM persons OFFSET 10" {
		t.Errorf("sql = %q", sql)
	}
}

// TestBuildInsert_SingleColumn covers the smallest non-trivial insert.
func TestBuildInsert_SingleColumn(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args, err := BuildInsert(persons,
		map[string]any{"name": "Ada"},
		[]string{"id"})
	if err != nil {
		t.Fatalf("BuildInsert: %v", err)
	}
	if sql != "INSERT INTO persons (name) VALUES ($1) RETURNING id" {
		t.Errorf("sql = %q", sql)
	}
	if !reflect.DeepEqual(args, []any{"Ada"}) {
		t.Errorf("args = %v", args)
	}
}

// TestBuildUpdate_MultiColumn confirms multiple SET clauses are emitted
// in sorted-column order with correct placeholder numbering — the WHERE
// placeholder must be one past the last SET placeholder.
func TestBuildUpdate_MultiColumn(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args, err := BuildUpdate(persons, "p1",
		map[string]any{"name": "Grace", "age": 85},
		[]string{"id"})
	if err != nil {
		t.Fatalf("BuildUpdate: %v", err)
	}
	const want = "UPDATE persons SET age = $1, name = $2 WHERE id = $3 RETURNING id"
	if sql != want {
		t.Errorf("sql = %q\nwant   %q", sql, want)
	}
	if !reflect.DeepEqual(args, []any{85, "Grace", "p1"}) {
		t.Errorf("args = %v", args)
	}
}

// TestBuildUpdate_Empty refuses an update with no SET — a no-op update
// is a SQL syntax error and almost always a caller bug.
func TestBuildUpdate_Empty(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	if _, _, err := BuildUpdate(persons, "p1", nil, []string{"id"}); err == nil {
		t.Error("expected error for empty SET map")
	}
}

// TestBuilders_NoPrimaryKey verifies the builders refuse to emit SQL
// for a table whose primary key the parser somehow didn't enforce.
// The parser actually requires exactly one pk per table, so an
// ir.TableDef without one is a defense-in-depth guard — built by
// hand here to exercise it.
func TestBuilders_NoPrimaryKey(t *testing.T) {
	notes := ir.TableDef{
		Name: "Notes",
		Fields: []ir.FieldDef{
			{Name: "body", Type: ir.FieldType{Base: "text"}},
		},
	}
	if _, _, err := BuildSelectByID(notes, []string{"body"}, "x"); err == nil {
		t.Error("BuildSelectByID on PK-less table: expected error")
	}
	if _, _, err := BuildUpdate(notes, "x", map[string]any{"body": "y"}, []string{"body"}); err == nil {
		t.Error("BuildUpdate on PK-less table: expected error")
	}
	if _, _, err := BuildDelete(notes, "x"); err == nil {
		t.Error("BuildDelete on PK-less table: expected error")
	}
}

// TestBuildSelect_FilterValueTypes confirms the builder doesn't care
// about the Go type of filter values — it just passes them through.
// Type coercion is Postgres's job; the builder only places the value
// in the args slice.
func TestBuildSelect_FilterValueTypes(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	cases := []any{int(42), int64(42), "Ada", true, nil}
	for _, v := range cases {
		_, args := BuildSelect(persons, []string{"id"}, ListOptions{
			Filter: map[string]any{"name": v},
		})
		if len(args) != 1 || args[0] != v {
			t.Errorf("for value %v (%T): args = %v", v, v, args)
		}
	}
}

// TestSQLTableName_Lowercases captures the convention that the SQL
// table name is the DSL name lowercased — the migrator emits names
// the same way, and the engine relies on this contract.
func TestSQLTableName_Lowercases(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	if got := SQLTableName(persons); got != "persons" {
		t.Errorf("SQLTableName = %q, want %q", got, "persons")
	}
}

// TestBuildSelect_OwnerScope pins the Postgres side of personal
// isolation: a non-nil OwnerScope adds a recipient equality predicate,
// and an empty UserID still emits the predicate (matching no rows)
// rather than dropping the filter.
func TestBuildSelect_OwnerScope(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args := BuildSelect(persons, []string{"id"}, ListOptions{
		OwnerScope: &OwnerScope{Column: "recipient_id", UserID: "u1"},
	})
	const want = "SELECT id FROM persons WHERE recipient_id = $1"
	if sql != want {
		t.Errorf("sql = %q, want %q", sql, want)
	}
	if !reflect.DeepEqual(args, []any{"u1"}) {
		t.Errorf("args = %v, want [u1]", args)
	}
	sqlEmpty, argsEmpty := BuildSelect(persons, []string{"id"}, ListOptions{
		OwnerScope: &OwnerScope{Column: "recipient_id", UserID: ""},
	})
	if sqlEmpty != want {
		t.Errorf("empty sql = %q, want %q", sqlEmpty, want)
	}
	if !reflect.DeepEqual(argsEmpty, []any{""}) {
		t.Errorf("empty args = %v, want [\"\"]", argsEmpty)
	}
}

// TestBuildSelect_PartitionWithOrderBy pins the per-parent window form:
// an inner row_number() partitioned by the FK ordered by the order
// clauses, an outer filter keeping the first N per parent, and no
// whole-query LIMIT.
func TestBuildSelect_PartitionWithOrderBy(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, args := BuildSelect(persons, []string{"id", "name"}, ListOptions{
		Predicate:      &Predicate{Op: OpIn, Column: "id", Value: []any{"p1", "p2"}},
		OrderBy:        []OrderClause{{Column: "age", Desc: true}},
		PartitionBy:    "group_id",
		PartitionLimit: 2,
		Limit:          10,
	})
	if strings.Contains(sql, "LIMIT") {
		t.Errorf("partition form must not emit whole-query LIMIT, got %q", sql)
	}
	for _, want := range []string{
		"PARTITION BY group_id ORDER BY age DESC",
		"row_number()",
		"__rn <= 2",
		"ORDER BY group_id ASC, __rn ASC",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("sql = %q, want substring %q", sql, want)
		}
	}
	if len(args) != 1 {
		t.Errorf("args = %v, want one predicate value", args)
	}
}

// TestBuildSelect_PartitionWithoutOrderBy falls back to the primary key
// for the window ordering when no orderBy is given.
func TestBuildSelect_PartitionWithoutOrderBy(t *testing.T) {
	persons := table(t, personsDSL, "Persons")
	sql, _ := BuildSelect(persons, []string{"id"}, ListOptions{
		PartitionBy:    "group_id",
		PartitionLimit: 1,
	})
	if !strings.Contains(sql, "PARTITION BY group_id ORDER BY id ASC") {
		t.Errorf("sql = %q, want pk fallback ordering", sql)
	}
	if strings.Contains(sql, "LIMIT") {
		t.Errorf("partition form must not emit LIMIT, got %q", sql)
	}
}

// TestStubSource_OwnerScope pins the in-memory stub side: rows of two
// users isolate to the caller, and an empty UserID sees nothing.
func TestStubSource_OwnerScope(t *testing.T) {
	const dsl = `
table Notes {
  id uuid pk
  recipient_id uuid
  body text
}
`
	notes := table(t, dsl, "Notes")
	src := &stubSource{rows: map[string][]map[string]any{
		"Notes": {
			{"id": "n1", "recipient_id": "u1", "body": "a"},
			{"id": "n2", "recipient_id": "u2", "body": "b"},
			{"id": "n3", "recipient_id": "u1", "body": "c"},
		},
	}}
	gotU1, err := src.List(context.Background(), notes, []string{"id"}, ListOptions{
		OwnerScope: &OwnerScope{Column: "recipient_id", UserID: "u1"},
	})
	if err != nil {
		t.Fatalf("List u1: %v", err)
	}
	if len(gotU1) != 2 {
		t.Fatalf("u1 sees %d rows, want 2", len(gotU1))
	}
	gotU2, err := src.List(context.Background(), notes, []string{"id"}, ListOptions{
		OwnerScope: &OwnerScope{Column: "recipient_id", UserID: "u2"},
	})
	if err != nil {
		t.Fatalf("List u2: %v", err)
	}
	if len(gotU2) != 1 || gotU2[0]["id"] != "n2" {
		t.Fatalf("u2 sees %v, want only n2", gotU2)
	}
	gotNone, err := src.List(context.Background(), notes, []string{"id"}, ListOptions{
		OwnerScope: &OwnerScope{Column: "recipient_id", UserID: ""},
	})
	if err != nil {
		t.Fatalf("List empty: %v", err)
	}
	if len(gotNone) != 0 {
		t.Fatalf("empty caller sees %d rows, want 0", len(gotNone))
	}
}
