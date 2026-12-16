package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/eventbus"
)

// stubSource is the test DataSource. It holds preloaded rows per table
// and a tiny mutation log so tests can assert on what hit the source.
type stubSource struct {
	rows map[string][]map[string]any
	log  []string
}

// stubWithCols returns a copy of row with every requested column
// present, filling absent ones with nil the way Postgres does (a
// requested column with no value reads as NULL, not as a missing
// key). Copies keep reads from aliasing the stored maps.
func stubWithCols(row map[string]any, cols []string) map[string]any {
	out := make(map[string]any, len(row)+len(cols))
	for k, v := range row {
		out[k] = v
	}
	for _, c := range cols {
		if _, ok := out[c]; !ok {
			out[c] = nil
		}
	}
	return out
}

func (s *stubSource) List(ctx context.Context, t ir.TableDef, cols []string, opt ListOptions) ([]map[string]any, error) {
	s.log = append(s.log, fmt.Sprintf("list %s", t.Name))
	rows := s.rows[t.Name]
	if opt.Predicate != nil {
		filtered := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			if stubEvalPredicate(opt.Predicate, r) {
				filtered = append(filtered, r)
			}
		}
		rows = filtered
	} else if len(opt.Filter) > 0 {
		filtered := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			match := true
			for k, v := range opt.Filter {
				if fmt.Sprint(r[k]) != fmt.Sprint(v) {
					match = false
					break
				}
			}
			if match {
				filtered = append(filtered, r)
			}
		}
		rows = filtered
	}
	if opt.GroupScope != nil {
		filtered := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			gid := fmt.Sprint(r["group_id"])
			for _, allowed := range opt.GroupScope {
				if gid == allowed {
					filtered = append(filtered, r)
					break
				}
			}
		}
		rows = filtered
	}
	if opt.OwnerScope != nil {
		filtered := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			if groupIDString(r[opt.OwnerScope.Column]) == opt.OwnerScope.UserID && opt.OwnerScope.UserID != "" {
				filtered = append(filtered, r)
			}
		}
		// An empty UserID matches nothing by construction above,
		// so an unauthenticated caller sees no rows.
		rows = filtered
	}
	if opt.PartitionLimit > 0 && opt.PartitionBy != "" {
		rows = stubApplyPartition(t, rows, opt)
	} else {
		if opt.VectorNear != nil {
			// Stub has no vector distance; keep insertion order.
			// Partition path never reaches here with VectorNear+limit
			// semantics the SQL builder owns; unit tests do not cover it.
		}
		if len(opt.OrderBy) > 0 {
			rows = append([]map[string]any{}, rows...)
			stubSortRows(rows, opt.OrderBy)
		}
		if opt.Offset > 0 && opt.Offset < len(rows) {
			rows = rows[opt.Offset:]
		} else if opt.Offset >= len(rows) {
			rows = nil
		}
		if opt.Limit > 0 && opt.Limit < len(rows) {
			rows = rows[:opt.Limit]
		}
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, stubWithCols(r, cols))
	}
	return out, nil
}

// stubApplyPartition groups rows by PartitionBy, sorts each group by
// OrderBy (primary-key order when empty), keeps at most
// PartitionLimit per group, and concatenates groups ordered by the
// partition key — mirroring buildSelectPartition's outer ORDER BY.
func stubApplyPartition(t ir.TableDef, rows []map[string]any, opt ListOptions) []map[string]any {
	groups := map[string][]map[string]any{}
	var keys []string
	for _, r := range rows {
		k := fmt.Sprint(r[opt.PartitionBy])
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], r)
	}
	order := opt.OrderBy
	if len(order) == 0 {
		order = []OrderClause{{Column: stubPKColumn(t)}}
	}
	for _, k := range keys {
		g := groups[k]
		stubSortRows(g, order)
		if opt.PartitionLimit < len(g) {
			groups[k] = g[:opt.PartitionLimit]
		}
	}
	// Deterministic outer order: partition key ascending.
	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	var out []map[string]any
	for _, k := range keys {
		out = append(out, groups[k]...)
	}
	return out
}

// stubSortRows sorts rows in place by the OrderBy clauses using string
// comparison, sufficient for the stub's deterministic test fixtures.
func stubSortRows(rows []map[string]any, order []OrderClause) {
	for i := range rows {
		for j := i + 1; j < len(rows); j++ {
			if stubRowLess(rows[j], rows[i], order) {
				rows[i], rows[j] = rows[j], rows[i]
			}
		}
	}
}

func stubRowLess(a, b map[string]any, order []OrderClause) bool {
	for _, c := range order {
		av, bv := fmt.Sprint(a[c.Column]), fmt.Sprint(b[c.Column])
		if av == bv {
			continue
		}
		if c.Desc {
			return av > bv
		}
		return av < bv
	}
	return false
}

func stubPKColumn(t ir.TableDef) string {
	for i := range t.Fields {
		if t.Fields[i].PrimaryKey {
			return t.Fields[i].Name
		}
	}
	return "id"
}

func (s *stubSource) GetByID(ctx context.Context, t ir.TableDef, cols []string, id any) (map[string]any, error) {
	s.log = append(s.log, fmt.Sprintf("getByID %s id=%v", t.Name, id))
	pk := stubPKColumn(t)
	for _, row := range s.rows[t.Name] {
		if fmt.Sprint(row[pk]) == fmt.Sprint(id) {
			return stubWithCols(row, cols), nil
		}
	}
	return nil, nil
}

func (s *stubSource) ListByForeignKey(ctx context.Context, t ir.TableDef, cols []string, fkCol string, fkValue any) ([]map[string]any, error) {
	out := []map[string]any{}
	for _, row := range s.rows[t.Name] {
		if fmt.Sprint(row[fkCol]) == fmt.Sprint(fkValue) {
			out = append(out, stubWithCols(row, cols))
		}
	}
	return out, nil
}

func (s *stubSource) LookupByIDs(ctx context.Context, t ir.TableDef, cols []string, ids []any) ([]map[string]any, error) {
	s.log = append(s.log, fmt.Sprintf("lookupByIDs %s len=%d", t.Name, len(ids)))
	if len(ids) == 0 {
		return nil, nil
	}
	want := map[string]bool{}
	for _, id := range ids {
		want[fmt.Sprint(id)] = true
	}
	var out []map[string]any
	for _, row := range s.rows[t.Name] {
		if want[fmt.Sprint(row["id"])] {
			out = append(out, stubWithCols(row, cols))
		}
	}
	return out, nil
}

func (s *stubSource) Insert(ctx context.Context, t ir.TableDef, values map[string]any, returningCols []string) (map[string]any, error) {
	row := map[string]any{"id": fmt.Sprintf("new-%d", len(s.rows[t.Name])+1)}
	for k, v := range values {
		row[k] = v
	}
	s.rows[t.Name] = append(s.rows[t.Name], row)
	s.log = append(s.log, "insert "+t.Name)
	return stubWithCols(row, returningCols), nil
}

func (s *stubSource) Update(ctx context.Context, t ir.TableDef, id any, values map[string]any, returningCols []string) (map[string]any, error) {
	for _, row := range s.rows[t.Name] {
		if fmt.Sprint(row["id"]) == fmt.Sprint(id) {
			for k, v := range values {
				row[k] = v
			}
			s.log = append(s.log, "update "+t.Name)
			return stubWithCols(row, returningCols), nil
		}
	}
	return nil, nil
}

// UpdateChecked is the stub's compare-and-set: the write applies only
// when the row's check column still holds the checked value, mirroring
// the Postgres AND predicate. A mismatch returns a nil row so the
// caller reports the move-race refusal.
func (s *stubSource) UpdateChecked(_ context.Context, t ir.TableDef, id any, values map[string]any, _ []string, checkCol string, checkVal any) (map[string]any, error) {
	for _, row := range s.rows[t.Name] {
		if fmt.Sprint(row["id"]) != fmt.Sprint(id) {
			continue
		}
		if fmt.Sprint(row[checkCol]) != fmt.Sprint(checkVal) {
			return nil, nil
		}
		for k, v := range values {
			row[k] = v
		}
		s.log = append(s.log, "update-checked "+t.Name)
		return row, nil
	}
	return nil, nil
}

// UpdateMatching is the stub's null-safe multi-column compare-and-set:
// the write applies only when every match column still holds its
// matched value, comparing through savedFilterID-style normalisation
// with nil and "" equal. A mismatch returns a nil row and writes
// nothing.
func (s *stubSource) UpdateMatching(_ context.Context, t ir.TableDef, id any, values map[string]any, _ []string, match map[string]any) (map[string]any, error) {
	for _, row := range s.rows[t.Name] {
		if fmt.Sprint(row["id"]) != fmt.Sprint(id) {
			continue
		}
		matched := true
		for col, want := range match {
			if savedFilterID(row[col]) != savedFilterID(want) {
				matched = false
				break
			}
		}
		if !matched {
			return nil, nil
		}
		for k, v := range values {
			row[k] = v
		}
		s.log = append(s.log, "update-matching "+t.Name)
		return row, nil
	}
	return nil, nil
}

func (s *stubSource) Aggregate(ctx context.Context, t ir.TableDef, numericCols, orderableCols []string, opt ListOptions) (map[string]any, error) {
	rows, _ := s.List(ctx, t, AllColumns(t), opt)
	out := map[string]any{"count": len(rows)}
	for _, c := range numericCols {
		var sum float64
		for _, r := range rows {
			f, ok := toFloat(r[c])
			if ok {
				sum += f
			}
		}
		out["sum_"+c] = sum
		if len(rows) > 0 {
			out["avg_"+c] = sum / float64(len(rows))
		} else {
			out["avg_"+c] = nil
		}
	}
	for _, c := range orderableCols {
		var minV, maxV any
		for _, r := range rows {
			if r[c] == nil {
				continue
			}
			if minV == nil || fmt.Sprint(r[c]) < fmt.Sprint(minV) {
				minV = r[c]
			}
			if maxV == nil || fmt.Sprint(r[c]) > fmt.Sprint(maxV) {
				maxV = r[c]
			}
		}
		out["min_"+c] = minV
		out["max_"+c] = maxV
	}
	return out, nil
}

func (s *stubSource) GroupBy(ctx context.Context, t ir.TableDef, byCols, numericCols, orderableCols []string, opt ListOptions) ([]map[string]any, error) {
	rows, _ := s.List(ctx, t, AllColumns(t), opt)
	groups := map[string][]map[string]any{}
	for _, r := range rows {
		var key []string
		for _, c := range byCols {
			key = append(key, fmt.Sprint(r[c]))
		}
		k := strings.Join(key, "|")
		groups[k] = append(groups[k], r)
	}
	var out []map[string]any
	for k, members := range groups {
		entry := map[string]any{"count": len(members)}
		// Preserve the members' own values (not the Sprint-joined
		// key): grouping "10" and re-emitting the string "10" would
		// corrupt Int keys and turn NULL into the literal "<nil>".
		// The joined key k only identifies the bucket.
		_ = k
		for _, c := range byCols {
			entry[c] = members[0][c]
		}
		for _, c := range numericCols {
			var sum float64
			for _, r := range members {
				f, ok := toFloat(r[c])
				if ok {
					sum += f
				}
			}
			entry["sum_"+c] = sum
			if len(members) > 0 {
				entry["avg_"+c] = sum / float64(len(members))
			}
		}
		for _, c := range orderableCols {
			var minV, maxV any
			for _, r := range members {
				if r[c] == nil {
					continue
				}
				if minV == nil || fmt.Sprint(r[c]) < fmt.Sprint(minV) {
					minV = r[c]
				}
				if maxV == nil || fmt.Sprint(r[c]) > fmt.Sprint(maxV) {
					maxV = r[c]
				}
			}
			entry["min_"+c] = minV
			entry["max_"+c] = maxV
		}
		out = append(out, entry)
	}
	return out, nil
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case float32:
		return float64(x), true
	}
	return 0, false
}

func (s *stubSource) Delete(ctx context.Context, t ir.TableDef, id any) error {
	rows := s.rows[t.Name]
	pk := stubPKColumn(t)
	for i, row := range rows {
		if fmt.Sprint(row[pk]) == fmt.Sprint(id) {
			s.rows[t.Name] = append(rows[:i], rows[i+1:]...)
			s.log = append(s.log, "delete "+t.Name)
			return nil
		}
	}
	return nil
}

// MoveSubtree is the in-memory SubtreeMover for tests: every row at or
// below oldPath is re-rooted under newParentPath, preserving the suffix
// below the moving node. Mirrors the SQL in PgxSource.MoveSubtree
// (subpath(path, strip) re-rooted), so rewrite tests exercise the same
// shape without a database.
func (s *stubSource) MoveSubtree(_ context.Context, t ir.TableDef, oldPath, newParentPath string, strip int) (int64, error) {
	var n int64
	for _, row := range s.rows[t.Name] {
		p, _ := row["path"].(string)
		if p != oldPath && !strings.HasPrefix(p, oldPath+".") {
			continue
		}
		suffix := p
		if strip > 0 {
			parts := strings.Split(p, ".")
			if strip < len(parts) {
				suffix = strings.Join(parts[strip:], ".")
			}
		}
		if newParentPath == "" {
			row["path"] = suffix
		} else {
			row["path"] = newParentPath + "." + suffix
		}
		n++
	}
	s.log = append(s.log, fmt.Sprintf("movesubtree %s old=%s newparent=%s", t.Name, oldPath, newParentPath))
	return n, nil
}

// stubEvalPredicate is a string-compared mini-evaluator the test
// stubs use to mimic the real DataSource's WHERE behavior. It does
// the same string coercion the original Filter map used, so the
// failure modes here match what tests have always seen.
func stubEvalPredicate(p *Predicate, row map[string]any) bool {
	switch p.Op {
	case OpAnd:
		for i := range p.Sub {
			if !stubEvalPredicate(&p.Sub[i], row) {
				return false
			}
		}
		return true
	case OpOr:
		if len(p.Sub) == 0 {
			return false
		}
		for i := range p.Sub {
			if stubEvalPredicate(&p.Sub[i], row) {
				return true
			}
		}
		return false
	case OpNot:
		if len(p.Sub) == 0 {
			return true
		}
		return !stubEvalPredicate(&p.Sub[0], row)
	case OpIsNull:
		want, _ := p.Value.(bool)
		_, present := row[p.Column]
		isNull := !present || row[p.Column] == nil
		return isNull == want
	case OpIn:
		got := fmt.Sprint(row[p.Column])
		if vs, ok := p.Value.([]any); ok {
			for _, v := range vs {
				if fmt.Sprint(v) == got {
					return true
				}
			}
		}
		return false
	case OpNin:
		got := fmt.Sprint(row[p.Column])
		if vs, ok := p.Value.([]any); ok {
			for _, v := range vs {
				if fmt.Sprint(v) == got {
					return false
				}
			}
		}
		return true
	default:
		got := fmt.Sprint(row[p.Column])
		want := fmt.Sprint(p.Value)
		switch p.Op {
		case OpEq:
			return got == want
		case OpNeq:
			return got != want
		case OpGt:
			return got > want
		case OpGte:
			return got >= want
		case OpLt:
			return got < want
		case OpLte:
			return got <= want
		case OpLike, OpILike:
			// Crude: treat the pattern as a substring (no % expansion)
			// — sufficient for the stub's tests.
			return strings.Contains(got, want)
		}
	}
	return false
}

func parseSchema(t *testing.T, dsl string) ir.Schema {
	t.Helper()
	s, err := parser.Parse("spike.dsl", []byte(dsl))
	if err != nil {
		t.Fatalf("parser.Parse: %v", err)
	}
	return s
}

func TestSpike_BuildAndQuery(t *testing.T) {
	const dsl = `
table Persons {
  id uuid pk
  name text
  age int
}

table Roles {
  id uuid pk
  label text
}
`
	s := parseSchema(t, dsl)
	src := &stubSource{rows: map[string][]map[string]any{
		"Persons": {
			{"id": "p1", "name": "Ada", "age": 36},
			{"id": "p2", "name": "Grace", "age": 85},
		},
		"Roles": {
			{"id": "r1", "label": "admin"},
		},
	}}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	result := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ persons { id name age } }`,
		Context:       context.Background(),
	})
	if len(result.Errors) > 0 {
		t.Fatalf("graphql errors: %v", result.Errors)
	}
	out, _ := json.Marshal(result.Data)
	const want = `{"persons":[{"age":36,"id":"p1","name":"Ada"},{"age":85,"id":"p2","name":"Grace"}]}`
	if string(out) != want {
		t.Errorf("data = %s\nwant   %s", out, want)
	}
}

func TestSpike_ByID(t *testing.T) {
	s := parseSchema(t, `
table Persons {
  id uuid pk
  name text
}
`)
	src := &stubSource{rows: map[string][]map[string]any{
		"Persons": {{"id": "p1", "name": "Ada"}},
	}}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	result := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ personsByID(id: "p1") { name } }`,
		Context:       context.Background(),
	})
	if len(result.Errors) > 0 {
		t.Fatalf("errors: %v", result.Errors)
	}
	out, _ := json.Marshal(result.Data)
	if string(out) != `{"personsByID":{"name":"Ada"}}` {
		t.Errorf("data = %s", out)
	}
}

// TestByID_MissResolvesNull is the regression test for <table>ByID on an id
// with no row erroring "Cannot return null for non-nullable field
// Persons.id": the datasource's nil map was returned as a typed nil, which
// graphql-go resolves as an object. A miss must answer null with no error,
// so callers such as the chat plugin's session lookup can tell "no row"
// from a failure.
func TestByID_MissResolvesNull(t *testing.T) {
	s := parseSchema(t, `
table Persons {
  id uuid pk
  name text
}
`)
	src := &stubSource{rows: map[string][]map[string]any{
		"Persons": {{"id": "p1", "name": "Ada"}},
	}}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	result := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ personsByID(id: "nope") { id name } }`,
		Context:       context.Background(),
	})
	if len(result.Errors) > 0 {
		t.Fatalf("errors: %v", result.Errors)
	}
	out, _ := json.Marshal(result.Data)
	if string(out) != `{"personsByID":null}` {
		t.Errorf("data = %s, want personsByID null", out)
	}
}

// TestSchema_Mutations covers create/update/delete round-trips
// through the stub source and the generic resolver path.
func TestSchema_Mutations(t *testing.T) {
	s := parseSchema(t, `
table Persons {
  id uuid pk
  name text
  age int
}
`)
	src := &stubSource{rows: map[string][]map[string]any{"Persons": {}}}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}

	// Create.
	result := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { createPersons(input: { name: "Ada", age: 36 }) { id name age } }`,
		Context:       context.Background(),
	})
	if len(result.Errors) > 0 {
		t.Fatalf("create errors: %v", result.Errors)
	}
	out, _ := json.Marshal(result.Data)
	if string(out) != `{"createPersons":{"age":36,"id":"new-1","name":"Ada"}}` {
		t.Errorf("create data = %s", out)
	}

	// Update.
	result = graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { updatePersons(id: "new-1", input: { name: "Grace" }) { id name age } }`,
		Context:       context.Background(),
	})
	if len(result.Errors) > 0 {
		t.Fatalf("update errors: %v", result.Errors)
	}
	out, _ = json.Marshal(result.Data)
	if string(out) != `{"updatePersons":{"age":36,"id":"new-1","name":"Grace"}}` {
		t.Errorf("update data = %s", out)
	}

	// Delete.
	result = graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `mutation { deletePersons(id: "new-1") }`,
		Context:       context.Background(),
	})
	if len(result.Errors) > 0 {
		t.Fatalf("delete errors: %v", result.Errors)
	}
	out, _ = json.Marshal(result.Data)
	if string(out) != `{"deletePersons":true}` {
		t.Errorf("delete data = %s", out)
	}

	// Verify the mutations actually hit the source.
	if len(src.rows["Persons"]) != 0 {
		t.Errorf("expected Persons empty after delete, got %v", src.rows["Persons"])
	}
}

// TestSchema_FilterLimit exercises the list field's filter, limit,
// and offset args. The orderBy path is implicit-tested by the stub
// (no actual sort), but the resolver wiring is the same — the SQL
// builder's BuildSelect test covers the SQL ORDER BY emission.
func TestSchema_FilterLimit(t *testing.T) {
	s := parseSchema(t, `
table Persons {
  id uuid pk
  name text
  age int
}
`)
	src := &stubSource{rows: map[string][]map[string]any{
		"Persons": {
			{"id": "p1", "name": "Ada", "age": 36},
			{"id": "p2", "name": "Grace", "age": 85},
			{"id": "p3", "name": "Ada", "age": 12},
		},
	}}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	result := graphql.Do(graphql.Params{
		Schema: gqlSchema,
		RequestString: `{ persons(filter: { name: { _eq: "Ada" } }, limit: 1) {
			id name age
		} }`,
		Context: context.Background(),
	})
	if len(result.Errors) > 0 {
		t.Fatalf("errors: %v", result.Errors)
	}
	out, _ := json.Marshal(result.Data)
	const want = `{"persons":[{"age":36,"id":"p1","name":"Ada"}]}`
	if string(out) != want {
		t.Errorf("data = %s\nwant   %s", out, want)
	}
}

// TestSchema_DateAndTimeColumns confirms the schema builder maps the
// date / time DSL types onto the dedicated Date / Time scalars and
// surfaces DateFilter / TimeFilter inputs with the ordering operators.
// Without this the pickers downstream have no typed wire shape to bind.
func TestSchema_DateAndTimeColumns(t *testing.T) {
	s := parseSchema(t, `
table Hours {
  id        uuid pk
  effective date filter
  open      time filter
}
`)
	src := &stubSource{rows: map[string][]map[string]any{
		"Hours": {
			{"id": "h1", "effective": "2026-05-28", "open": "09:00:00"},
		},
	}}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	// Date and Time scalars must be reachable through the type map.
	types := gqlSchema.TypeMap()
	if types["Date"] == nil {
		t.Errorf("Date scalar not registered on schema")
	}
	if types["Time"] == nil {
		t.Errorf("Time scalar not registered on schema")
	}
	if types["DateFilter"] == nil {
		t.Errorf("DateFilter input not registered on schema")
	}
	if types["TimeFilter"] == nil {
		t.Errorf("TimeFilter input not registered on schema")
	}
	// And the values must round-trip through a query: the stub already
	// stores ISO strings; the resolver hands them to DateScalar.Serialize
	// which validates and passes through.
	result := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ hours { id effective open } }`,
		Context:       context.Background(),
	})
	if len(result.Errors) > 0 {
		t.Fatalf("query errors: %v", result.Errors)
	}
	out, _ := json.Marshal(result.Data)
	const want = `{"hours":[{"effective":"2026-05-28","id":"h1","open":"09:00:00"}]}`
	if string(out) != want {
		t.Errorf("data = %s\nwant   %s", out, want)
	}
}

// TestSchema_Relation covers FK field resolution. A Person row has a
// role_id; the engine should expose person.role as a Role lookup
// resolved against the Roles table on demand.
func TestSchema_Relation(t *testing.T) {
	s := parseSchema(t, `
table Roles {
  id uuid pk
  label text
}

table Persons {
  id uuid pk
  name text
  role_id uuid ->Roles.id
}
`)
	src := &stubSource{rows: map[string][]map[string]any{
		"Roles":   {{"id": "r1", "label": "admin"}},
		"Persons": {{"id": "p1", "name": "Ada", "role_id": "r1"}},
	}}
	gqlSchema, err := BuildGraphQLSchema(s, src, nil, nil)
	if err != nil {
		t.Fatalf("BuildGraphQLSchema: %v", err)
	}
	result := graphql.Do(graphql.Params{
		Schema:        gqlSchema,
		RequestString: `{ persons { name role { label } } }`,
		Context:       context.Background(),
	})
	if len(result.Errors) > 0 {
		t.Fatalf("errors: %v", result.Errors)
	}
	out, _ := json.Marshal(result.Data)
	const want = `{"persons":[{"name":"Ada","role":{"label":"admin"}}]}`
	if string(out) != want {
		t.Errorf("data = %s\nwant   %s", out, want)
	}
}

func TestBoundCallerRootFields(t *testing.T) {
	storageRoot := t.TempDir()
	dsl := fmt.Sprintf(`
table Groups {
  id uuid pk
}

table Tickets {
  id uuid pk
  group_id uuid ->Groups.id
  title text

  @scoped
}

table Users {
  id uuid pk
  name text
}

table Notes {
  id uuid pk
  user_id uuid ->Users.id
  body text

  @personal(user_id)
}

series ScopedMetrics {
  recorded_at timestamptz time pk default(now())
  group_id uuid ->Groups.id filter
  metric text filter
  value decimal

  @scoped
}

file ScopedFiles {
  id uuid pk
  group_id uuid ->Groups.id
  filename text
  storage_key text hidden
  confirmed_at timestamptz ?
  size_bytes int

  @storage(local, root=%s)
  @scoped
}

channel doc.* "Collaborative editing" {
  access open
}
`, storageRoot)
	s := parseSchema(t, dsl)

	calls := map[string]int{}
	extra := func(name string) *graphql.Field {
		return &graphql.Field{
			Type: graphql.String,
			Resolve: func(graphql.ResolveParams) (any, error) {
				calls[name]++
				return name, nil
			},
		}
	}
	listHookRan := 0
	hooks := NewHooks()
	hooks.BeforeList(AllTables, func(context.Context, ir.TableDef, *ListOptions) error {
		listHookRan++
		return nil
	})
	eng, err := New(Config{
		IR:    s,
		Hub:   eventbus.NewHub(),
		Hooks: hooks,
		ExtraQueries: graphql.Fields{
			"effectivePermission":   extra("effectivePermission"),
			"viewer":                extra("viewer"),
			"savedTreeFilterAccess": extra("savedTreeFilterAccess"),
			"canPerform":            extra("canPerform"),
			"ticketFunnel":          extra("ticketFunnel"),
		},
		ExtraMutations: graphql.Fields{
			"ensurePersonalGroup": extra("ensurePersonalGroup"),
		},
	})
	if err != nil {
		t.Fatalf("engine.New: %v", err)
	}

	// Derive the generated root fields of every bound-safe table
	// independently from the schema shape.
	expanded, _, err := ExpandTicketKinds(s)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	expected := map[string]map[string]bool{
		"query":        {},
		"mutation":     {},
		"subscription": {},
	}
	for _, name := range expanded.TableNames() {
		td := expanded.Tables[name]
		if !td.Directives.Scoped || td.Directives.Personal != "" {
			continue
		}
		base := lowerFirst(name)
		expected["query"][base] = true
		expected["query"][base+"ByID"] = true
		expected["query"][base+"Aggregate"] = true
		expected["query"][base+"GroupedBy"] = true
		if len(DwellableColumns(td)) > 0 {
			expected["query"][base+"Dwell"] = true
			expected["query"][base+"Flows"] = true
		}
		if td.Series != nil {
			expected["query"][base+"Series"] = true
		}
		if td.File != nil {
			expected["query"][base+"DownloadURL"] = true
			expected["mutation"]["requestUpload"+name] = true
			expected["mutation"]["requestUpdate"+name] = true
			expected["mutation"]["confirmUpload"+name] = true
			expected["mutation"]["delete"+name] = true
		} else {
			expected["mutation"]["create"+name] = true
			expected["mutation"]["create"+name+"Bulk"] = true
			expected["mutation"]["update"+name] = true
			expected["mutation"]["delete"+name] = true
		}
		expected["subscription"][base+"Events"] = true
	}

	sc := eng.Schema()
	actual := map[string]map[string]bool{
		"query":        {},
		"mutation":     {},
		"subscription": {},
	}
	rootFields := map[string]map[string]bool{
		"query":    {},
		"mutation": {},
	}
	for name := range sc.QueryType().Fields() {
		rootFields["query"][name] = true
	}
	if sc.MutationType() != nil {
		for name := range sc.MutationType().Fields() {
			rootFields["mutation"][name] = true
		}
	}
	if sc.SubscriptionType() != nil {
		rootFields["subscription"] = map[string]bool{}
		for name := range sc.SubscriptionType().Fields() {
			rootFields["subscription"][name] = true
		}
	}
	opDocument := func(kind, field string) string {
		return kind + " { " + field + " }"
	}
	boundCtx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human", GroupBound: "system.acme"})
	unboundCtx := auth.WithUser(context.Background(), auth.User{ID: "u1", Kind: "human"})
	notAvailable := func(err error) bool {
		if err == nil {
			return false
		}
		if be, ok := err.(boundNotAvailableError); ok {
			return be.Extensions()["code"] == "NOT_AVAILABLE_TO_APP"
		}
		return false
	}

	for kind, fields := range rootFields {
		for name := range fields {
			actual[kind][name] = true
			doc := opDocument(kind, name)
			if expected[kind][name] {
				if err := eng.boundRootFieldError(boundCtx, doc, ""); err != nil {
					t.Errorf("bound caller refused generated %s %s: %v", kind, name, err)
				}
				continue
			}
			if err := eng.boundRootFieldError(boundCtx, doc, ""); err == nil {
				t.Errorf("bound caller admitted non-bound-safe %s %s", kind, name)
			} else if !notAvailable(err) {
				t.Errorf("bound caller refusal of %s %s = %v, want code NOT_AVAILABLE_TO_APP", kind, name, err)
			}
			if err := eng.boundRootFieldError(unboundCtx, doc, ""); err != nil {
				t.Errorf("unbound caller refused %s %s: %v", kind, name, err)
			}
		}
	}
	for kind, names := range expected {
		for name := range names {
			if !actual[kind][name] {
				t.Errorf("expected generated %s field %q is missing from the built schema", kind, name)
			}
		}
	}

	// The real server extras and channel fields must all be refused, and a
	// refused operation must run nothing — not even the allowed root fields
	// selected beside the refused one.
	for _, name := range []string{"savedTreeFilterAccess", "ticketFunnel", "ensurePersonalGroup"} {
		if !actual["query"][name] && !actual["mutation"][name] {
			t.Fatalf("%s is not in the built schema", name)
		}
	}
	if !actual["mutation"]["publish"] {
		t.Fatal("channel publish mutation is not in the built schema")
	}
	if !actual["subscription"]["events"] {
		t.Fatal("channel events subscription is not in the built schema")
	}

	for _, tc := range []struct {
		query string
		extra string
	}{
		{`query { savedTreeFilterAccess }`, "savedTreeFilterAccess"},
		{`query { ticketFunnel }`, "ticketFunnel"},
		{`query { users { id } }`, ""},
		{`mutation { ensurePersonalGroup }`, "ensurePersonalGroup"},
		{`mutation { publish(type: "doc.open") }`, ""},
		{`subscription { events }`, ""},
		{`subscription { usersEvents { id } }`, ""},
		{`query { tickets { id } savedTreeFilterAccess }`, "savedTreeFilterAccess"},
	} {
		for k := range calls {
			calls[k] = 0
		}
		listHookRan = 0
		res := eng.Execute(boundCtx, tc.query, nil)
		if len(res.Errors) == 0 {
			t.Errorf("%s: bound caller got no error", tc.query)
			continue
		}
		for _, e := range res.Errors {
			if e.Extensions["code"] != "NOT_AVAILABLE_TO_APP" {
				t.Errorf("%s: code = %v, want NOT_AVAILABLE_TO_APP", tc.query, e.Extensions["code"])
			}
		}
		if tc.extra != "" && calls[tc.extra] != 0 {
			t.Errorf("%s: refused resolver ran %d times", tc.query, calls[tc.extra])
		}
		if listHookRan != 0 {
			t.Errorf("%s: a hook ran despite the refusal", tc.query)
		}
	}

	// Websocket subscriptions use the same gate.
	if eng.ws.BoundRootFieldGate == nil {
		t.Fatal("websocket BoundRootFieldGate is not wired")
	}
	if err := eng.ws.BoundRootFieldGate(boundCtx, `subscription { events { resourceID } }`, ""); !notAvailable(err) {
		t.Errorf("websocket gate refusal = %v, want NOT_AVAILABLE_TO_APP", err)
	}
	if err := eng.ws.BoundRootFieldGate(unboundCtx, `subscription { events { resourceID } }`, ""); err != nil {
		t.Errorf("websocket gate refused unbound caller: %v", err)
	}

	// An unbound caller is unaffected by the gate.
	if res := eng.Execute(unboundCtx, `query { savedTreeFilterAccess }`, nil); len(res.Errors) != 0 {
		t.Errorf("unbound caller refused extra field: %v", res.Errors)
	}
	if calls["savedTreeFilterAccess"] != 1 {
		t.Errorf("unbound extra resolver calls = %d, want 1", calls["savedTreeFilterAccess"])
	}
}

func TestBoundSafeResourcesGolden(t *testing.T) {
	core, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatalf("parse core schema: %v", err)
	}
	// The engine derives its bound-safe set from the ticket-expanded schema,
	// so the golden compares that same view.
	expanded, _, err := ExpandTicketKinds(core)
	if err != nil {
		t.Fatalf("ExpandTicketKinds: %v", err)
	}
	got := BoundSafeResources(expanded)
	want := []string{
		"accessrequests",
		"conversations",
		"files",
		"grouptemplates",
		"savedviews",
		"templatetickets",
		"ticketattachments",
		"ticketcommentanchors",
		"ticketcommentmentions",
		"ticketcomments",
		"ticketcommentturns",
		"ticketlinks",
		"ticketlog",
		"tickets",
		"tickettags",
		"tickettemplatehistory",
		"tickettemplates",
		"webappfiles",
		"webapps",
		"webappversions",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("bound-safe core resources =\n%v\nwant\n%v\n(update the checked-in list when a @scoped table is added or removed)", got, want)
	}
	t.Run("a new @scoped table changes the set", func(t *testing.T) {
		clone := expanded
		clone.Tables = make(map[string]ir.TableDef, len(expanded.Tables)+1)
		for name, td := range expanded.Tables {
			clone.Tables[name] = td
		}
		clone.Tables["GoldenProbe"] = ir.TableDef{
			Name:       "GoldenProbe",
			Directives: ir.TableDirectives{Scoped: true},
		}
		probe := BoundSafeResources(clone)
		if reflect.DeepEqual(probe, want) {
			t.Fatal("adding a @scoped table did not change BoundSafeResources; the golden list would not fail")
		}
		found := false
		for _, r := range probe {
			if r == "goldenprobe" {
				found = true
			}
		}
		if !found {
			t.Fatalf("probe table not in derived set: %v", probe)
		}
	})
}
