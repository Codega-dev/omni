package schemaops

import (
	"encoding/json"
	"strings"
	"testing"

	"example.com/omni/gen/migration"
)

const renameDSL = `table States {
  id   uuid pk default(gen_random_uuid())
  name text
}

rename States {
  match name changes_requested
  set   name malformed
}
`

// TestResult_StandingAndChanges: a row rename is a standing step, on
// every plan; Changes leaves it out, NoOp still means an empty op list.
func TestResult_StandingAndChanges(t *testing.T) {
	s, err := Parse([]byte(renameDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	renames := migration.RenameOps(s)
	if len(renames) != 1 {
		t.Fatalf("rename ops = %d, want 1", len(renames))
	}

	// Fresh database: the table is created, then the rename stands.
	fresh := resultFromOps(s, append(migration.Diff(migration.BuildDesired(s), migration.Schema{}), renames...))
	if fresh.NoOp {
		t.Error("fresh plan is NoOp")
	}
	last := fresh.Steps[len(fresh.Steps)-1]
	if !last.Standing || !strings.HasPrefix(last.Description, "rename rows") {
		t.Errorf("last step = %+v, want a standing row rename", last)
	}
	changes := fresh.Changes()
	if len(changes) != len(fresh.Steps)-1 {
		t.Errorf("changes = %d, want %d (every step but the rename)", len(changes), len(fresh.Steps)-1)
	}
	for _, c := range changes {
		if c.Standing {
			t.Errorf("Changes holds standing step %q", c.Description)
		}
	}

	// Converged database: only the rename is on the plan.
	converged := resultFromOps(s, renames)
	if converged.NoOp {
		t.Error("a plan holding a rename step is NoOp — NoOp must keep meaning an empty op list")
	}
	if len(converged.Steps) != 1 {
		t.Errorf("converged steps = %d, want the rename still listed", len(converged.Steps))
	}
	if got := converged.Changes(); len(got) != 0 {
		t.Errorf("converged changes = %+v, want none", got)
	}

	if empty := resultFromOps(s, nil); !empty.NoOp || len(empty.Changes()) != 0 {
		t.Errorf("empty plan: NoOp=%v changes=%d", empty.NoOp, len(empty.Changes()))
	}

	// The field is serialised only when set.
	b, _ := json.Marshal(converged.Steps[0])
	if !strings.Contains(string(b), `"standing":true`) {
		t.Errorf("standing step JSON = %s", b)
	}
	b, _ = json.Marshal(changes[0])
	if strings.Contains(string(b), "standing") {
		t.Errorf("non-standing step JSON carries standing: %s", b)
	}
}
