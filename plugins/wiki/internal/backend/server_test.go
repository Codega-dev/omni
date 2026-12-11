package backend

import "testing"

// TestNewerRow checks the per-path duplicate tie-break that keeps List's
// version token stable: the newest confirmedAt wins, and equal timestamps fall
// back to the larger id so the choice is deterministic across calls.
func TestNewerRow(t *testing.T) {
	cases := []struct {
		name                       string
		aConfirmed, aID            string
		bConfirmed, bID            string
		want                       bool
	}{
		{"newer timestamp wins", "2026-08-08T10:00:01Z", "id-a", "2026-08-08T10:00:00Z", "id-b", true},
		{"older timestamp loses", "2026-08-08T09:59:59Z", "id-a", "2026-08-08T10:00:00Z", "id-b", false},
		{"tie breaks to larger id", "2026-08-08T10:00:00Z", "id-b", "2026-08-08T10:00:00Z", "id-a", true},
		{"tie loses to larger id", "2026-08-08T10:00:00Z", "id-a", "2026-08-08T10:00:00Z", "id-b", false},
	}
	for _, c := range cases {
		if got := newerRow(c.aConfirmed, c.aID, c.bConfirmed, c.bID); got != c.want {
			t.Errorf("%s: newerRow=%v, want %v", c.name, got, c.want)
		}
	}
}
