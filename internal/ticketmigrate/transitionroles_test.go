package ticketmigrate

import (
	"reflect"
	"testing"
)

// TestLegacyTransitionRoles pins the mapping the backfill applies to the
// superseded actor_kind / auto_fire pair before the columns are dropped.
func TestLegacyTransitionRoles(t *testing.T) {
	for _, tc := range []struct {
		kind string
		auto bool
		want []string
	}{
		{"plugin", false, []string{"kind:plugin"}},
		{"plugin", true, []string{"kind:plugin"}},
		{"human", true, []string{"kind:human", "kind:plugin"}},
		{"human", false, []string{"kind:human"}},
		{"", false, []string{"kind:human"}},
		{"", true, []string{"kind:human"}},
		{"weird", true, []string{"kind:human"}},
	} {
		if got := legacyTransitionRoles(tc.kind, tc.auto); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("legacyTransitionRoles(%q, %v) = %v, want %v", tc.kind, tc.auto, got, tc.want)
		}
	}
}
