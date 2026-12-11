package engine

import (
	"strings"
	"testing"

	"example.com/omni/gen/parser"
)

// A uuid column accepts the substring operators (_ilike / _search) so a table
// can filter its id column by a pasted fragment. Postgres has no ILIKE over
// uuid, so the predicate must compare through a ::text cast — without it the
// pushed-down filter would error the whole query.
func TestUUIDFilter_SubstringOpsCastToText(t *testing.T) {
	src := `table Items {
  id   uuid pk
  name text
}
`
	s, err := parser.Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	tbl := s.Tables["Items"]
	id := *tbl.FieldsByName["id"]

	preds := columnPredicates(id, map[string]any{"_search": "2b69"})
	if len(preds) != 1 || preds[0].Op != OpSearchILIKE || !preds[0].CastText {
		t.Fatalf("uuid _search predicate = %+v, want OpSearchILIKE with CastText", preds)
	}
	sql, args := BuildSelect(tbl, []string{"id"}, ListOptions{Predicate: &preds[0]})
	if !strings.Contains(sql, "id::text ILIKE $1") {
		t.Errorf("uuid _search SQL missing cast: %s", sql)
	}
	if len(args) != 1 || args[0] != "%2b69%" {
		t.Errorf("args = %v, want [%%2b69%%]", args)
	}

	preds = columnPredicates(id, map[string]any{"_ilike": "2b69%"})
	if len(preds) != 1 || preds[0].Op != OpILike || !preds[0].CastText {
		t.Fatalf("uuid _ilike predicate = %+v, want OpILike with CastText", preds)
	}
	sql, args = BuildSelect(tbl, []string{"id"}, ListOptions{Predicate: &preds[0]})
	if !strings.Contains(sql, "id::text ILIKE $1") {
		t.Errorf("uuid _ilike SQL missing cast: %s", sql)
	}
	if len(args) != 1 || args[0] != "2b69%" {
		t.Errorf("args = %v, want [2b69%%]", args)
	}
}

// Text columns keep the uncast comparison — the cast is uuid-only.
func TestUUIDFilter_TextColumnStaysUncast(t *testing.T) {
	src := `table Items {
  id   uuid pk
  name text
}
`
	s, err := parser.Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	tbl := s.Tables["Items"]
	preds := columnPredicates(*tbl.FieldsByName["name"], map[string]any{"_search": "foo"})
	if len(preds) != 1 || preds[0].CastText {
		t.Fatalf("text _search predicate = %+v, want no CastText", preds)
	}
	sql, _ := BuildSelect(tbl, []string{"id"}, ListOptions{Predicate: &preds[0]})
	if !strings.Contains(sql, "name ILIKE $1") || strings.Contains(sql, "name::text") {
		t.Errorf("text _search SQL changed: %s", sql)
	}
}

// The GraphQL surface: UUIDFilter exposes _ilike and _search (but not the
// case-sensitive _like — meaningless for hex ids), so a client can actually
// send the substring filter the SQL layer now supports.
func TestUUIDFilter_SchemaExposesSubstringOps(t *testing.T) {
	fields := scalarFilterFields("uuid", nil)
	for _, want := range []string{"_ilike", "_search"} {
		if _, ok := fields[want]; !ok {
			t.Errorf("UUIDFilter missing %s", want)
		}
	}
	if _, ok := fields["_like"]; ok {
		t.Error("UUIDFilter should not expose _like")
	}
}
