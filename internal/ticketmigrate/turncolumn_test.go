package ticketmigrate

import (
	"strings"
	"testing"
)

// TestPlanTurnRename pins the decision matrix: fresh installs no-op, the
// pre-rename shape renames, the post-rename shape no-ops, and the two
// ambiguous shapes refuse rather than guess.
func TestPlanTurnRename(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		hasTable, hasOwner, hasTurn bool
		wantRename                  bool
		wantErr                     string
	}{
		{"fresh install, no table", false, false, false, false, ""},
		{"pre-rename", true, true, false, true, ""},
		{"post-rename", true, false, true, false, ""},
		{"both columns", true, true, true, false, "both owner and turn"},
		{"neither column", true, false, false, false, "neither owner nor turn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planTurnRename(tc.hasTable, tc.hasOwner, tc.hasTurn)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("planTurnRename = %v, want nil", err)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("planTurnRename err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if got != tc.wantRename {
				t.Errorf("planTurnRename = %v, want %v", got, tc.wantRename)
			}
		})
	}
}

// TestTurnColumnReportString pins the operator-facing boot-log lines so
// they stay greppable.
func TestTurnColumnReportString(t *testing.T) {
	s := TurnColumnReport{RenamedColumn: true, RenamedIndex: true, RenamedConstraint: true}.String()
	if !strings.Contains(s, "renamed workflowstates.owner to turn") {
		t.Errorf("rename report = %q", s)
	}
	s = TurnColumnReport{DryRun: true, RenamedColumn: true}.String()
	if !strings.Contains(s, "would rename") {
		t.Errorf("dry-run report = %q, want the would-rename wording", s)
	}
	s = TurnColumnReport{}.String()
	if !strings.Contains(s, "nothing to do") {
		t.Errorf("no-op report = %q", s)
	}
}
