package ticketmigrate

import (
	"strings"
	"testing"
)

// legacyRow is one SAVED workflowstates row from before state_type/turn
// existed: kind is the only lifecycle signal, both new columns are NULL.
// A fresh-start fixture (rows already carrying state_type/turn) would
// prove nothing — the migration only touches NULLs.
var legacyBackfillFixture = []struct {
	name          string
	kind          string
	category      string
	wantStateType string
	wantTurn      string
}{
	{"entry", "initial", "open", "todo", "human"},
	{"human gate", "human", "open", "todo", "human"},
	{"computer work", "plugin", "in_progress", "in_progress", "computer"},
	{"human close", "terminal", "done", "done", "human"},
	{"dropped close", "terminal", "dropped", "done", "human"},
}

// TestKindBackfill_MappingCoversLegacyKinds pins the kind -> (state_type,
// turn) derivation for every legacy kind value against the saved-rows
// fixture.
func TestKindBackfill_MappingCoversLegacyKinds(t *testing.T) {
	for _, row := range legacyBackfillFixture {
		st, turn, ok := kindBackfillValues(row.kind)
		if !ok {
			t.Errorf("kind %q: not mapped", row.kind)
			continue
		}
		if st != row.wantStateType || turn != row.wantTurn {
			t.Errorf("kind %q: got (%s, %s), want (%s, %s)",
				row.kind, st, turn, row.wantStateType, row.wantTurn)
		}
	}
}

// TestKindBackfill_UnknownKindLeftAlone: empty or unknown kinds map to
// nothing — the migration leaves those columns NULL rather than invent a
// value a producer would then trust.
func TestKindBackfill_UnknownKindLeftAlone(t *testing.T) {
	for _, kind := range []string{"", "bogus", "INITIAL"} {
		if _, _, ok := kindBackfillValues(kind); ok {
			t.Errorf("kind %q: mapped, want unmapped", kind)
		}
	}
}

// TestKindBackfill_SQLMatchesMapping: the executed UPDATE must derive
// exactly what the unit-tested mapping says — one WHEN arm per mapped
// kind in each CASE, COALESCE so converged values survive, and a WHERE
// clause that matches only incomplete rows (re-runs touch nothing).
func TestKindBackfill_SQLMatchesMapping(t *testing.T) {
	for _, kind := range []string{"initial", "human", "plugin", "terminal"} {
		st, turn, _ := kindBackfillValues(kind)
		if !strings.Contains(backfillUpdate, "WHEN '"+kind+"' THEN '"+st+"'") {
			t.Errorf("UPDATE has no state_type arm for kind %q -> %q", kind, st)
		}
		if !strings.Contains(backfillUpdate, "WHEN '"+kind+"' THEN '"+turn+"'") {
			t.Errorf("UPDATE has no turn arm for kind %q -> %q", kind, turn)
		}
	}
	if !strings.Contains(backfillUpdate, "COALESCE(state_type") ||
		!strings.Contains(backfillUpdate, "COALESCE(turn") {
		t.Error("UPDATE overwrites converged columns instead of filling NULLs")
	}
	if !strings.Contains(backfillUpdate, "WHERE state_type IS NULL OR turn IS NULL") {
		t.Error("UPDATE predicate does not select exactly the incomplete rows")
	}
}
