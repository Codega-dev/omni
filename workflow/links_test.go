package workflow

import "testing"

func TestLookup_KnownAndUnknown(t *testing.T) {
	for _, kind := range []string{"relates_to", "blocks", "validates", "mitigates", "duplicates", "part_of"} {
		if _, ok := Lookup(kind); !ok {
			t.Errorf("Lookup(%q) = false, want true", kind)
		}
	}
	if _, ok := Lookup("blocked_by"); ok {
		t.Error("Lookup(blocked_by) = true, want false — blocked_by is derived, not stored")
	}
	if _, ok := Lookup("bogus"); ok {
		t.Error("Lookup(bogus) = true, want false")
	}
}

func TestLabel_OutwardInward(t *testing.T) {
	if got := Label("blocks", true); got != "blocks" {
		t.Errorf("outward blocks = %q", got)
	}
	if got := Label("blocks", false); got != "is blocked by" {
		t.Errorf("inward blocks = %q", got)
	}
	if got := Label("part_of", true); got != "is part of" {
		t.Errorf("outward part_of = %q", got)
	}
	if got := Label("part_of", false); got != "has part" {
		t.Errorf("inward part_of = %q", got)
	}
	if got := Label("relates_to", false); got != "relates to" {
		t.Errorf("inward relates_to = %q", got)
	}
}

func TestCanonicalEndpoints_SymmetricOnly(t *testing.T) {
	from, to := CanonicalEndpoints("b", "a", "relates_to")
	if from != "a" || to != "b" {
		t.Errorf("relates_to not normalised: %q %q", from, to)
	}
	from, to = CanonicalEndpoints("b", "a", "blocks")
	if from != "b" || to != "a" {
		t.Errorf("blocks must stay directional: %q %q", from, to)
	}
}

func TestLinkCounts_OutwardInward(t *testing.T) {
	edges := []Edge{
		{FromTicketID: "a", ToTicketID: "b", Kind: "blocks"},
		{FromTicketID: "c", ToTicketID: "a", Kind: "blocks"},
		{FromTicketID: "a", ToTicketID: "d", Kind: "relates_to"},
		{FromTicketID: "e", ToTicketID: "a", Kind: "relates_to"},
		{FromTicketID: "f", ToTicketID: "a", Kind: "part_of"},
		{FromTicketID: "a", ToTicketID: "g", Kind: "part_of"},
	}
	got := LinkCounts("a", edges)
	if got["blocks"] != 1 {
		t.Errorf("blocks = %d, want 1", got["blocks"])
	}
	if got["blocked_by"] != 1 {
		t.Errorf("blocked_by = %d, want 1", got["blocked_by"])
	}
	if got["relates_to"] != 2 {
		t.Errorf("relates_to = %d, want 2", got["relates_to"])
	}
	if got["has_part"] != 1 {
		t.Errorf("has_part = %d, want 1", got["has_part"])
	}
	if got["part_of"] != 1 {
		t.Errorf("part_of = %d, want 1", got["part_of"])
	}
}
