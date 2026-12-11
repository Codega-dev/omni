package schemaops

import (
	"strings"
	"testing"
)

const gfGroups = "table Groups {\n  id uuid pk\n  path ltree\n}\n"
const gfUsers = "table Users {\n  id uuid pk\n}\n"
const gfCoreOrders = "table g1_Orders {\n  id uuid pk\n  group_id uuid ->Groups.id\n  @scoped\n}\n"

func gfMerge(t *testing.T, frags []Fragment) []Fragment {
	t.Helper()
	if err := CheckNoDuplicateBlocks(frags); err != nil {
		t.Fatalf("duplicate blocks: %v", err)
	}
	return frags
}

func gfParsed(t *testing.T, frags []Fragment) (Fragment, []Fragment) {
	t.Helper()
	merged, err := Parse(MergeSchemaFragments(frags))
	if err != nil {
		t.Fatalf("parse merged: %v", err)
	}
	_ = merged
	var target Fragment
	for _, f := range frags {
		if f.OwnerKind == "group" {
			target = f
		}
	}
	return target, frags
}

// TestFragmentOwner pins that ownership comes from the columns, and that a
// legacy row with none reads core for core-* and a plugin otherwise.
func TestFragmentOwner(t *testing.T) {
	for _, tc := range []struct {
		f        Fragment
		kind, id string
	}{
		{Fragment{Name: "acme", OwnerKind: "group", OwnerID: "g-1"}, "group", "g-1"},
		{Fragment{Name: "mci", OwnerKind: "plugin", OwnerID: "mci"}, "plugin", "mci"},
		{Fragment{Name: "core-auth", OwnerKind: "core"}, "core", ""},
		{Fragment{Name: "core-auth"}, "core", ""},
		{Fragment{Name: "core"}, "core", ""},
		{Fragment{Name: "mci"}, "plugin", "mci"},
	} {
		kind, id := FragmentOwner(tc.f)
		if kind != tc.kind || id != tc.id {
			t.Errorf("%+v = %q,%q want %q,%q", tc.f, kind, id, tc.kind, tc.id)
		}
	}
}

// TestCheckGroupFragment_Rule1 pins the block-kind gate: a ticket, series,
// or file block in a group fragment is refused naming the block and rule.
func TestCheckGroupFragment_Rule1(t *testing.T) {
	for _, tc := range []struct{ kind, dsl string }{
		{"ticket", "ticket Requests {\n  component text\n}\n"},
		{"series", "series Metrics {\n  at timestamptz time pk\n}\n"},
		{"file", "file Docs {\n  id uuid pk\n  storage_key text hidden\n  confirmed_at timestamptz ?\n  size_bytes int\n  @storage(local, path=\"/tmp\")\n}\n"},
	} {
		frags := gfMerge(t, []Fragment{
			{Name: "core-a", DSL: gfGroups + "\n" + gfUsers},
			{Name: "g1", OwnerKind: "group", OwnerID: "g1", DSL: tc.dsl},
		})
		merged, err := Parse(MergeSchemaFragments(frags))
		if err != nil {
			// A lone ticket without its anchor fails parse before the
			// rule check; still a refusal, but assert via a core that
			// parses: give the ticket an anchor-free table form instead.
			// For series/file the parse may succeed — check the rule.
			if tc.kind == "ticket" {
				continue
			}
			t.Fatalf("parse: %v", err)
		}
		var gf Fragment
		for _, f := range frags {
			if f.OwnerKind == "group" && f.Name == "g1" {
				gf = f
			}
		}
		if err := CheckGroupFragment(gf, frags, merged); err == nil {
			t.Errorf("%s block accepted, want rule-1 refusal", tc.kind)
		} else if !strings.Contains(err.Error(), "rule 1") {
			t.Errorf("%s error %q does not name rule 1", tc.kind, err)
		}
	}
}

// TestCheckGroupFragment_Rule1Ticket pins the ticket refusal with a
// parseable core anchor present.
func TestCheckGroupFragment_Rule1Ticket(t *testing.T) {
	core := gfGroups + "\n" + gfUsers + "\ntable Tickets {\n  id uuid pk\n  group_id uuid ->Groups.id\n  title text\n  @scoped\n}\n"
	frags := []Fragment{
		{Name: "core-a", DSL: core},
		{Name: "g1", OwnerKind: "group", OwnerID: "g1", DSL: "ticket Requests {\n  component text\n}\n"},
	}
	merged, err := Parse(MergeSchemaFragments(frags))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var gf Fragment
	for _, f := range frags {
		if f.OwnerKind == "group" && f.Name == "g1" {
			gf = f
		}
	}
	err = CheckGroupFragment(gf, frags, merged)
	if err == nil {
		t.Fatal("ticket block in group fragment accepted")
	}
	if !strings.Contains(err.Error(), "Requests") || !strings.Contains(err.Error(), "rule 1") {
		t.Errorf("error %q must name the block and rule 1", err)
	}
}

// TestCheckGroupFragment_Rule2 pins @scoped: a table without it is refused.
func TestCheckGroupFragment_Rule2(t *testing.T) {
	frags := []Fragment{
		{Name: "core-a", DSL: gfGroups + "\n" + gfUsers},
		{Name: "g1", OwnerKind: "group", OwnerID: "g1", DSL: "table g1_Orders {\n  id uuid pk\n}\n"},
	}
	merged, err := Parse(MergeSchemaFragments(frags))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var gf Fragment
	for _, f := range frags {
		if f.OwnerKind == "group" && f.Name == "g1" {
			gf = f
		}
	}
	err = CheckGroupFragment(gf, frags, merged)
	if err == nil {
		t.Fatal("unscoped table accepted")
	}
	if !strings.Contains(err.Error(), "g1_Orders") || !strings.Contains(err.Error(), "rule 2") {
		t.Errorf("error %q must name the block and rule 2", err)
	}
}

// TestCheckGroupFragment_Rule3ForeignKeys pins the reference direction: a
// group table may point at its own fragment or core, never a plugin or
// another group.
func TestCheckGroupFragment_Rule3ForeignKeys(t *testing.T) {
	core := gfGroups + "\n" + gfUsers
	plugin := "table Gadgets {\n  id uuid pk\n}\n"
	other := "table h_Prefs {\n  id uuid pk\n  group_id uuid ->Groups.id\n  @scoped\n}\n"
	good := "table g1_Orders {\n  id uuid pk\n  group_id uuid ->Groups.id\n  owner_id uuid ->Users.id\n  @scoped\n}\n" +
		"table g1_Lines {\n  id uuid pk\n  group_id uuid ->Groups.id\n  order_id uuid ->g1_Orders.id\n  @scoped\n}\n"
	frags := []Fragment{
		{Name: "core-a", DSL: core},
		{Name: "mci", DSL: plugin},
		{Name: "h", OwnerKind: "group", OwnerID: "h", DSL: other},
		{Name: "g1", OwnerKind: "group", OwnerID: "g1", DSL: good},
	}
	merged, err := Parse(MergeSchemaFragments(frags))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var gf Fragment
	for _, f := range frags {
		if f.OwnerKind == "group" && f.Name == "g1" {
			gf = f
		}
	}
	if err := CheckGroupFragment(gf, frags, merged); err != nil {
		t.Errorf("group table referencing Users and same-fragment table refused: %v", err)
	}

	for _, tc := range []struct {
		name, dsl, want string
	}{
		{"plugin", "table g1_Orders {\n  id uuid pk\n  group_id uuid ->Groups.id\n  gadget_id uuid ->Gadgets.id\n  @scoped\n}\n", "plugin"},
		{"other group", "table g1_Orders {\n  id uuid pk\n  group_id uuid ->Groups.id\n  pref_id uuid ->h_Prefs.id\n  @scoped\n}\n", `fragment "h"`},
	} {
		bad := []Fragment{
			{Name: "core-a", DSL: core},
			{Name: "mci", DSL: plugin},
			{Name: "h", OwnerKind: "group", OwnerID: "h", DSL: other},
			{Name: "g1", OwnerKind: "group", OwnerID: "g1", DSL: tc.dsl},
		}
		m, err := Parse(MergeSchemaFragments(bad))
		if err != nil {
			t.Fatalf("%s: parse: %v", tc.name, err)
		}
		var g Fragment
		for _, f := range bad {
			if f.OwnerKind == "group" && f.Name == "g1" {
				g = f
			}
		}
		err = CheckGroupFragment(g, bad, m)
		if err == nil {
			t.Errorf("FK into %s accepted", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), "g1_Orders") || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "rule 3") {
			t.Errorf("FK into %s: error %q must name the block, %q and rule 3", tc.name, err, tc.want)
		}
	}
}

// TestCheckGroupFragment_Rule4 pins the global namespace: a name core owns
// is refused with its owner named.
func TestCheckGroupFragment_Rule4(t *testing.T) {
	frags := []Fragment{
		{Name: "core-a", DSL: gfGroups + "\n" + gfUsers + "\n" + gfCoreOrders},
		{Name: "g1", OwnerKind: "group", OwnerID: "g1", DSL: "table g1_Orders {\n  id uuid pk\n  group_id uuid ->Groups.id\n  @scoped\n}\n"},
	}
	// The merge itself would fail the duplicate check; the rule-4 check
	// runs first so the message names the owner.
	var gf Fragment
	for _, f := range frags {
		if f.OwnerKind == "group" && f.Name == "g1" {
			gf = f
		}
	}
	merged, err := Parse(MergeSchemaFragments([]Fragment{{Name: "core-a", DSL: gfGroups + "\n" + gfUsers + "\n" + gfCoreOrders}}))
	if err != nil {
		t.Fatalf("parse core: %v", err)
	}
	// Add the group's table to the merge view so rule 2 lookups succeed;
	// rule 4 fires before any of that matters.
	merged2, err := Parse(MergeSchemaFragments([]Fragment{
		{Name: "core-a", DSL: gfGroups + "\n" + gfUsers},
		{Name: "g1", OwnerKind: "group", OwnerID: "g1", DSL: "table g1_Orders {\n  id uuid pk\n  group_id uuid ->Groups.id\n  @scoped\n}\n"},
	}))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	_ = merged
	err = CheckGroupFragment(gf, frags, merged2)
	if err == nil {
		t.Fatal("name collision accepted")
	}
	if !strings.Contains(err.Error(), "g1_Orders") || !strings.Contains(err.Error(), "core-a") || !strings.Contains(err.Error(), "rule 4") {
		t.Errorf("error %q must name the block, its owner and rule 4", err)
	}
}

// TestCheckGroupFragment_Rule1Rename pins the rename half of rule 1: a
// rename for the fragment's own table passes, one for another table fails.
func TestCheckGroupFragment_Rule1Rename(t *testing.T) {
	core := gfGroups + "\ntable Users {\n  id uuid pk\n  name text\n}\n"
	own := "table g1_Orders {\n  id uuid pk\n  group_id uuid ->Groups.id\n  title text\n  @scoped\n}\n" +
		"rename g1_Orders {\n  match title a\n  set title b\n}\n"
	frags := []Fragment{
		{Name: "core-a", DSL: core},
		{Name: "g1", OwnerKind: "group", OwnerID: "g1", DSL: own},
	}
	merged, err := Parse(MergeSchemaFragments(frags))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var gf Fragment
	for _, f := range frags {
		if f.OwnerKind == "group" && f.Name == "g1" {
			gf = f
		}
	}
	if err := CheckGroupFragment(gf, frags, merged); err != nil {
		t.Errorf("rename for own table refused: %v", err)
	}

	foreign := "table g1_Orders {\n  id uuid pk\n  group_id uuid ->Groups.id\n  title text\n  @scoped\n}\n" +
		"rename Users {\n  match name a\n  set name b\n}\n"
	bad := []Fragment{
		{Name: "core-a", DSL: core},
		{Name: "g1", OwnerKind: "group", OwnerID: "g1", DSL: foreign},
	}
	m2, err := Parse(MergeSchemaFragments(bad))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var g2 Fragment
	for _, f := range bad {
		if f.OwnerKind == "group" && f.Name == "g1" {
			g2 = f
		}
	}
	err = CheckGroupFragment(g2, bad, m2)
	if err == nil {
		t.Fatal("rename for another table accepted")
	}
	if !strings.Contains(err.Error(), "Users") || !strings.Contains(err.Error(), "rule 1") {
		t.Errorf("error %q must name the block and rule 1", err)
	}
}

// TestCheckFragmentReferences_CoreGroup pins the apply-time ownership
// direction: a core fragment referencing a group table is refused, while a
// group table referencing Users and a same-fragment table passes.
func TestCheckFragmentReferences_CoreGroup(t *testing.T) {
	// Core referencing a group table: refused.
	bad := []Fragment{
		{Name: "core-a", DSL: gfGroups + "\n" + gfUsers + "\ntable CoreThing {\n  id uuid pk\n  pref_id uuid ->h_Prefs.id\n}\n"},
		{Name: "g1", OwnerKind: "group", OwnerID: "g1", DSL: "table h_Prefs {\n  id uuid pk\n  group_id uuid ->Groups.id\n  @scoped\n}\n"},
	}
	if err := CheckFragmentReferences(bad); err == nil {
		t.Error("core referencing a group table accepted")
	} else if !strings.Contains(err.Error(), "CoreThing") || !strings.Contains(err.Error(), "h_Prefs") {
		t.Errorf("error %q must name both tables", err)
	}

	// Group referencing Users and a same-fragment table: passes.
	good := []Fragment{
		{Name: "core-a", DSL: gfGroups + "\n" + gfUsers},
		{Name: "g1", OwnerKind: "group", OwnerID: "g1", DSL: "table g1_Orders {\n  id uuid pk\n  group_id uuid ->Groups.id\n  owner_id uuid ->Users.id\n  @scoped\n}\ntable g1_Lines {\n  id uuid pk\n  group_id uuid ->Groups.id\n  order_id uuid ->g1_Orders.id\n  @scoped\n}\n"},
	}
	if err := CheckFragmentReferences(good); err != nil {
		t.Errorf("group referencing Users and same-fragment table refused: %v", err)
	}
}

func rule5Frag(name, kind, dsl string) Fragment {
	return Fragment{Name: name, OwnerKind: kind, OwnerID: name, DSL: dsl}
}

// TestCheckOwnerPrefix_Rule5 pins the prefix: an unprefixed table is refused
// with the block, the fragment and the required shape; a prefixed one is
// accepted; the Table half takes no underscore and a capital first letter.
func TestCheckOwnerPrefix_Rule5(t *testing.T) {
	err := CheckOwnerPrefix(rule5Frag("acme", "group", "table Notes {\n  id uuid pk\n}\n"), false)
	want := `block "Notes" in fragment "acme": tables in a group fragment are named <handle>_<Table>, e.g. acme_Notes (rule 5)`
	if err == nil || err.Error() != want {
		t.Errorf("unprefixed: %v\nwant %s", err, want)
	}
	if err := CheckOwnerPrefix(rule5Frag("acme", "group", "table acme_Notes {\n  id uuid pk\n}\n\nrename acme_Notes {\n  match a b\n  set a c\n}\n"), false); err != nil {
		t.Errorf("prefixed refused: %v", err)
	}
	for _, bad := range []string{
		"acme_Meeting_Notes", // underscore in the Table half
		"acme_notes",         // Table half must be capitalised
		"acme_",              // empty Table half
		"other_Notes",        // someone else's handle
		"acmeNotes",          // no separator
	} {
		if err := CheckOwnerPrefix(rule5Frag("acme", "group", "table "+bad+" {\n  id uuid pk\n}\n"), false); err == nil || !strings.Contains(err.Error(), "rule 5") {
			t.Errorf("%s: err = %v, want a rule-5 refusal", bad, err)
		}
	}
	// A rename block is held to the same shape.
	if err := CheckOwnerPrefix(rule5Frag("acme", "group", "rename Notes {\n  match a b\n  set a c\n}\n"), false); err == nil {
		t.Error("unprefixed rename accepted")
	}
}

// TestCheckOwnerPrefix_PluginExemption: a non-packaged plugin fragment is
// refused without the prefix, a packaged one (exempt) is accepted without.
func TestCheckOwnerPrefix_PluginExemption(t *testing.T) {
	f := rule5Frag("gadgets", "plugin", "table Widgets {\n  id uuid pk\n}\n")
	err := CheckOwnerPrefix(f, false)
	if err == nil || !strings.Contains(err.Error(), "gadgets_Widgets") || !strings.Contains(err.Error(), "rule 5") {
		t.Errorf("non-packaged plugin: %v", err)
	}
	if err := CheckOwnerPrefix(f, true); err != nil {
		t.Errorf("packaged plugin refused: %v", err)
	}
	if err := CheckOwnerPrefix(rule5Frag("core-a", "core", "table Widgets {\n  id uuid pk\n}\n"), true); err != nil {
		t.Errorf("core refused: %v", err)
	}
}

// TestCheckGroupFragment_Rule5 runs the prefix through the group check.
func TestCheckGroupFragment_Rule5(t *testing.T) {
	frags := []Fragment{
		{Name: "core-a", DSL: gfGroups + "\n" + gfUsers},
		{Name: "acme", OwnerKind: "group", OwnerID: "g", DSL: "table Notes {\n  id uuid pk\n  group_id uuid ->Groups.id\n  @scoped\n}\n"},
	}
	merged, err := Parse(MergeSchemaFragments(frags))
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckGroupFragment(frags[1], frags, merged); err == nil || !strings.Contains(err.Error(), "rule 5") {
		t.Errorf("unprefixed group table: %v, want rule 5", err)
	}
}
