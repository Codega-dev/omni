package schemaops

import (
	"strings"
	"testing"
)

func TestCheckHandleShape(t *testing.T) {
	for _, ok := range []string{"acme", "a1", "ab", "acme2024", strings.Repeat("a", 24)} {
		if err := CheckHandleShape(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "a", "1acme", "Acme", "ac_me", "ac-me", "ac me", strings.Repeat("a", 25), "acme_"} {
		if err := CheckHandleShape(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestReservedNames(t *testing.T) {
	frags := []Fragment{
		{Name: "core-a", DSL: "table Users {\n  id uuid pk\n}\n\ntable Notes {\n  id uuid pk\n}\n"},
		{Name: "mci", OwnerKind: "plugin", OwnerID: "mci", DSL: "table Hidden {\n  id uuid pk\n}\n"},
	}
	core := CoreTableNames(frags)
	if strings.Join(core, ",") != "Notes,Users" {
		t.Fatalf("core tables = %v", core)
	}
	r := ReservedNames(frags, core, []string{"git"}, []string{"beta"})
	for name, by := range map[string]string{"users": "core table Users", "git": "plugin git", "beta": "group handle beta", "mci": "fragment mci", "core": "core fragment core-a"} {
		err := CheckNameNotReserved(name, "", r)
		if err == nil || !strings.Contains(err.Error(), by) {
			t.Errorf("%q: err %v, want it to name %q", name, err, by)
		}
	}
	if err := CheckNameNotReserved("acme", "", r); err != nil {
		t.Errorf("acme refused: %v", err)
	}
	if err := CheckNameNotReserved("mci", "mci", r); err != nil {
		t.Errorf("own name refused: %v", err)
	}
}

// TestReservedNames_CoreFamilyComesFromTheFragments: "core" is reserved
// because a core fragment is in the list, not by a name written into
// ReservedNames; a set with no core fragment reserves no family name.
func TestReservedNames_CoreFamilyComesFromTheFragments(t *testing.T) {
	withCore := ReservedNames([]Fragment{{Name: "core-auth"}, {Name: "core-plugins"}}, nil, nil, nil)
	if by := withCore["core"]; by != "core fragment core-auth" {
		t.Errorf(`with core fragments, "core" reserved by %q, want core fragment core-auth`, by)
	}
	none := ReservedNames([]Fragment{{Name: "mci", OwnerKind: OwnerPlugin, OwnerID: "mci"}}, nil, nil, nil)
	if by, ok := none["core"]; ok {
		t.Errorf(`with no core fragment, "core" is reserved by %q`, by)
	}
	// A plugin fragment does not reserve a family name.
	if by, ok := ReservedNames([]Fragment{{Name: "mci-extra", OwnerKind: OwnerPlugin, OwnerID: "mci-extra"}}, nil, nil, nil)["mci"]; ok {
		t.Errorf(`plugin fragment mci-extra reserved "mci" (%q)`, by)
	}
}
