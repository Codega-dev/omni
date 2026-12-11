package main

import "testing"

// The bugs workflow as the stages query hands it over: category then
// name, so "applied" comes before "detected". Ranking must recover the
// workflow's forward order regardless.
func TestFunnelStageRanks_RecoversWorkflowOrder(t *testing.T) {
	ids := []string{"applied", "detected", "changes_requested", "confirmed", "fix_approved", "fix_proposed", "auto_resolved", "dismissed", "implemented"}
	edges := [][2]string{
		{"detected", "confirmed"},
		{"detected", "auto_resolved"},
		{"confirmed", "fix_proposed"},
		{"confirmed", "dismissed"},
		{"fix_proposed", "fix_approved"},
		{"fix_proposed", "changes_requested"},
		{"changes_requested", "fix_proposed"}, // loop back
		{"fix_approved", "applied"},
		{"applied", "implemented"},
	}
	got := funnelStageRanks(ids, map[string]bool{"detected": true}, edges)
	want := map[string]int{
		"detected": 0, "confirmed": 1, "auto_resolved": 1, "fix_proposed": 2, "dismissed": 2,
		"fix_approved": 3, "changes_requested": 3, "applied": 4, "implemented": 5,
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("rank[%s] = %d, want %d", id, got[id], w)
		}
	}
}

// A cycle nothing leads into still ranks every state, deterministically
// from the first id in tie-break order.
func TestFunnelStageRanks_RootlessCycle(t *testing.T) {
	got := funnelStageRanks([]string{"b", "a"}, nil, [][2]string{{"a", "b"}, {"b", "a"}})
	if got["b"] != 0 || got["a"] != 1 {
		t.Fatalf("ranks = %v, want b=0 a=1", got)
	}
}

// Self-loops, edges to states outside the stage set, and states with no
// transitions at all never disturb the ranking.
func TestFunnelStageRanks_IgnoresStrayEdges(t *testing.T) {
	got := funnelStageRanks([]string{"start", "end", "orphan"}, map[string]bool{"start": true},
		[][2]string{{"start", "start"}, {"start", "end"}, {"end", "elsewhere"}, {"elsewhere", "start"}})
	want := map[string]int{"start": 0, "end": 1, "orphan": 0}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("rank[%s] = %d, want %d", id, got[id], w)
		}
	}
}
