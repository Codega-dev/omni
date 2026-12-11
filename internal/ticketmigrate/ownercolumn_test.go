package ticketmigrate

import (
	"strings"
	"testing"
)

// TestPlanOwnerRename pins the decision matrix: fresh installs no-op, the
// pre-rename shape renames, the post-rename shape no-ops, and the two
// ambiguous shapes refuse rather than guess.
func TestPlanOwnerRename(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		hasTable, hasReporter, has bool
		wantRename                 bool
		wantErr                    string
	}{
		{"fresh install, no table", false, false, false, false, ""},
		{"pre-rename", true, true, false, true, ""},
		{"post-rename", true, false, true, false, ""},
		{"both columns", true, true, true, false, "both reporter_id and owner_user_id"},
		{"neither column", true, false, false, false, "neither reporter_id nor owner_user_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planOwnerRename(tc.hasTable, tc.hasReporter, tc.has)
			if tc.wantErr == "" && err != nil {
				t.Fatalf("planOwnerRename = %v, want nil", err)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("planOwnerRename err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if got != tc.wantRename {
				t.Errorf("planOwnerRename = %v, want %v", got, tc.wantRename)
			}
		})
	}
}

// TestOwnerColumnReportString pins the operator-facing lines so the
// migrate-ticket-owner output stays greppable.
func TestOwnerColumnReportString(t *testing.T) {
	s := OwnerColumnReport{RenamedColumn: true, RenamedIndex: true, RenamedConstraint: true}.String()
	if !strings.Contains(s, "renamed tickets.reporter_id to owner_user_id") {
		t.Errorf("rename report = %q", s)
	}
	s = OwnerColumnReport{DryRun: true, RenamedColumn: true}.String()
	if !strings.Contains(s, "would rename") {
		t.Errorf("dry-run report = %q, want the would-rename wording", s)
	}
	s = OwnerColumnReport{}.String()
	if !strings.Contains(s, "nothing to do") {
		t.Errorf("no-op report = %q", s)
	}
}
