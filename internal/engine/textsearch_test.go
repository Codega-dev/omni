package engine

import (
	"strings"
	"testing"

	"example.com/omni/gen/parser"
)

func TestSearch_ILIKEFallback(t *testing.T) {
	// `name` is plain text — _search must fall back to ILIKE wrap.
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
	pred := &Predicate{Op: OpSearchILIKE, Column: "name", Value: "foo"}
	sql, args := BuildSelect(tbl, []string{"id"}, ListOptions{Predicate: pred})
	if !strings.Contains(sql, "name ILIKE $1") {
		t.Errorf("expected ILIKE in %s", sql)
	}
	if len(args) != 1 || args[0] != "%foo%" {
		t.Errorf("args = %v, want [\"%%foo%%\"]", args)
	}
}

func TestSearch_TSQueryWhenSearchable(t *testing.T) {
	src := `table Items {
  id   uuid pk
  name text searchable
}
`
	s, err := parser.Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	if !s.Tables["Items"].FieldsByName["name"].Searchable {
		t.Fatal("Searchable flag did not propagate from parser")
	}
	tbl := s.Tables["Items"]
	pred := &Predicate{Op: OpSearchTSQuery, Column: "name", Value: "foo bar"}
	sql, args := BuildSelect(tbl, []string{"id"}, ListOptions{Predicate: pred})
	if !strings.Contains(sql, "to_tsvector('english', name) @@ websearch_to_tsquery") {
		t.Errorf("expected tsvector clause in %s", sql)
	}
	if len(args) != 1 || args[0] != "foo bar" {
		t.Errorf("args = %v", args)
	}
}

func TestSearch_RejectedOnNonText(t *testing.T) {
	src := `table T {
  id    uuid pk
  count int searchable
}
`
	_, err := parser.Parse("t.dsl", []byte(src))
	if err == nil || !strings.Contains(err.Error(), "only valid on text") {
		t.Fatalf("expected error rejecting searchable on int, got %v", err)
	}
}
