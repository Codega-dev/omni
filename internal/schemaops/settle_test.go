package schemaops

import (
	"encoding/json"
	"strings"
	"testing"

	"example.com/omni/gen/migration"
)

const settleDSL = `table States {
  id   uuid pk default(gen_random_uuid())
  name text
}

rename States {
  match name a
  set   name b
}
`

// TestSettle_RenderRows: a counted rename with a nonzero count renders the
// row count on the step and serialises it.
func TestSettle_RenderRows(t *testing.T) {
	s, err := Parse([]byte(settleDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	rr := migration.RenameRows{
		Table:   "states",
		Match:   []migration.Assignment{{Column: "name", Value: "a"}},
		Set:     []migration.Assignment{{Column: "name", Value: "b"}},
		Counted: true,
		Rows:    3,
	}
	res := resultFromOps(s, []migration.Op{rr})
	if len(res.Steps) != 1 {
		t.Fatalf("steps = %d, want 1", len(res.Steps))
	}
	step := res.Steps[0]
	if !step.Standing {
		t.Errorf("step.Standing = false, want true")
	}
	if step.Rows != 3 {
		t.Errorf("step.Rows = %d, want 3", step.Rows)
	}
	if res.NoOp {
		t.Error("plan holding a rename step is NoOp")
	}
	b, err := json.Marshal(step)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(b), `"rows":3`) {
		t.Errorf("step JSON = %s, want rows:3", b)
	}
	if got := res.Changes(); len(got) != 0 {
		t.Errorf("changes = %+v, want none", got)
	}
}

// TestSettle_UncountedRendersWithoutRows: an uncounted rename carries no row
// count and the field is omitted from JSON.
func TestSettle_UncountedRendersWithoutRows(t *testing.T) {
	s, err := Parse([]byte(settleDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	rr := migration.RenameRows{
		Table: "states",
		Match: []migration.Assignment{{Column: "name", Value: "a"}},
		Set:   []migration.Assignment{{Column: "name", Value: "b"}},
	}
	res := resultFromOps(s, []migration.Op{rr})
	if len(res.Steps) != 1 {
		t.Fatalf("steps = %d, want 1", len(res.Steps))
	}
	if res.Steps[0].Rows != 0 {
		t.Errorf("step.Rows = %d, want 0", res.Steps[0].Rows)
	}
	b, err := json.Marshal(res.Steps[0])
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(b), `"rows"`) {
		t.Errorf("uncounted step JSON carries rows: %s", b)
	}
}

// TestSettle_EmptyIsNoOp: no ops means NoOp and no changes.
func TestSettle_EmptyIsNoOp(t *testing.T) {
	s, err := Parse([]byte(settleDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	res := resultFromOps(s, nil)
	if !res.NoOp {
		t.Error("empty plan is not NoOp")
	}
	if got := res.Changes(); len(got) != 0 {
		t.Errorf("changes = %+v, want none", got)
	}
}
