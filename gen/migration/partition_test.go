package migration

import (
	"reflect"
	"testing"
)

// stripPartitionKey lets a partitioned parent compare equal to its DSL
// shape: Postgres forces every partition key column into the PK while
// the DSL cannot declare partitioning at all.
func TestStripPartitionKey(t *testing.T) {
	if got := stripPartitionKey(nil, []string{"occurred_at"}); got != nil {
		t.Errorf("nil pk = %v, want nil", got)
	}
	plain := &PrimaryKey{Name: "t_pkey", Columns: []string{"id"}}
	if got := stripPartitionKey(plain, nil); !reflect.DeepEqual(got, plain) {
		t.Errorf("no partkey = %v, want unchanged", got)
	}
	parted := &PrimaryKey{Name: "auditevents_pkey", Columns: []string{"id", "occurred_at"}}
	got := stripPartitionKey(parted, []string{"occurred_at"})
	if !reflect.DeepEqual(got.Columns, []string{"id"}) {
		t.Errorf("stripped columns = %v, want [id]", got.Columns)
	}
	if got.Name != "auditevents_pkey" {
		t.Errorf("stripped name = %q, want the constraint name preserved", got.Name)
	}
	// The caller's slice must not be mutated: the strip writes into a
	// copy's view, and the original still holds the full key.
	if !reflect.DeepEqual(parted.Columns, []string{"id", "occurred_at"}) {
		t.Errorf("input mutated: %v", parted.Columns)
	}
	multi := &PrimaryKey{Columns: []string{"a", "p1", "b", "p2"}}
	if got := stripPartitionKey(multi, []string{"p1", "p2"}); !reflect.DeepEqual(got.Columns, []string{"a", "b"}) {
		t.Errorf("multi-key strip = %v", got.Columns)
	}
	if got := stripPartitionKey(&PrimaryKey{Columns: []string{"occurred_at"}}, []string{"occurred_at"}); got != nil {
		t.Errorf("fully-consumed key = %v, want nil (diffs loudly, never silently)", got)
	}
}
