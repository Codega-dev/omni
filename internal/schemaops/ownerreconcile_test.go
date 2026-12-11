package schemaops

import "testing"

// TestPlanOwnerBackfill pins the boot reconcile: a table seeded with
// core-auth, mci, a group with a handle and a group with none comes out as
// core / plugin / acme / unchanged-still-group, and a second pass changes
// nothing.
func TestPlanOwnerBackfill(t *testing.T) {
	frags := []Fragment{
		{Name: "core-auth", DSL: "x"},
		{Name: "mci", DSL: "x"},
		{Name: "group:11111111", DSL: "x"},
		{Name: "group:22222222", DSL: "x"},
	}
	handles := map[string]string{"11111111": "acme"}
	changes := PlanOwnerBackfill(frags, handles)
	if len(changes) != 4 {
		t.Fatalf("changes = %+v, want 4", changes)
	}
	after := ApplyOwnerChanges(frags, changes)
	want := []Fragment{
		{Name: "core-auth", OwnerKind: "core"},
		{Name: "mci", OwnerKind: "plugin", OwnerID: "mci"},
		{Name: "acme", OwnerKind: "group", OwnerID: "11111111"},
		{Name: "group:22222222", OwnerKind: "group", OwnerID: "22222222"},
	}
	for i, w := range want {
		g := after[i]
		if g.Name != w.Name || g.OwnerKind != w.OwnerKind || g.OwnerID != w.OwnerID {
			t.Errorf("row %d = %q %s/%s, want %q %s/%s", i, g.Name, g.OwnerKind, g.OwnerID, w.Name, w.OwnerKind, w.OwnerID)
		}
	}
	if again := PlanOwnerBackfill(after, handles); len(again) != 0 {
		t.Errorf("second run changed %+v, want nothing", again)
	}
}

// TestPlanOwnerBackfill_LegacyGroupRecovers: a group whose legacy row was
// given its owner while it had no handle sets one later; the next pass
// renames the row to the handle (owner unchanged), and the pass after that
// changes nothing. Owned rows with handle names are never touched.
func TestPlanOwnerBackfill_LegacyGroupRecovers(t *testing.T) {
	frags := []Fragment{
		{Name: "acme", OwnerKind: "group", OwnerID: "11111111"},
		{Name: "group:22222222", OwnerKind: "group", OwnerID: "22222222"},
	}
	handles := map[string]string{"11111111": "acme", "22222222": "beta"}
	changes := PlanOwnerBackfill(frags, handles)
	if len(changes) != 1 || changes[0] != (OwnerChange{Name: "group:22222222", NewName: "beta", OwnerKind: "group", OwnerID: "22222222"}) {
		t.Fatalf("changes = %+v, want only group:22222222 renamed to beta", changes)
	}
	after := ApplyOwnerChanges(frags, changes)
	if again := PlanOwnerBackfill(after, handles); len(again) != 0 {
		t.Errorf("second pass changed %+v, want nothing", again)
	}
	// Still no handle: the owned legacy row is left as it is.
	if ch := PlanOwnerBackfill(frags, map[string]string{"11111111": "acme"}); len(ch) != 0 {
		t.Errorf("legacy row with no handle changed: %+v", ch)
	}
}

// A rename never lands on another fragment's name.
func TestPlanOwnerBackfill_RenameCollision(t *testing.T) {
	frags := []Fragment{{Name: "acme", OwnerKind: "plugin", OwnerID: "acme"}, {Name: "group:g1"}}
	ch := PlanOwnerBackfill(frags, map[string]string{"g1": "acme"})
	if len(ch) != 1 || ch[0].NewName != "group:g1" || ch[0].OwnerKind != "group" {
		t.Errorf("changes = %+v, want owner set, no rename", ch)
	}
}
