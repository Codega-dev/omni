package migration

import (
	"reflect"
	"testing"

	"example.com/omni/gen/parser"
)

func TestRequiredExtensions_None(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`
table Plain {
  id   uuid  pk  default(gen_random_uuid())
  name text
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := RequiredExtensions(s)
	if len(got) != 0 {
		t.Errorf("got %v, want []", got)
	}
}

func TestRequiredExtensions_Ltree(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`
table Tree {
  id   uuid   pk  default(gen_random_uuid())
  path ltree
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := RequiredExtensions(s)
	want := []string{"ltree"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestRequiredExtensions_Series confirms a series block opts into the
// timescaledb extension. ltree also surfaces here when a hierarchical
// tag column is present.
func TestRequiredExtensions_Series(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`
series Metrics {
  recorded_at timestamptz time pk
  tag         ltree       hierarchical
  value       decimal
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := RequiredExtensions(s)
	want := []string{"ltree", "timescaledb"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestRequiredExtensions_DedupesAcrossTables(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`
table A {
  id   uuid   pk  default(gen_random_uuid())
  path ltree
}
table B {
  id   uuid   pk  default(gen_random_uuid())
  path ltree
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := RequiredExtensions(s)
	want := []string{"ltree"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
