package ltree

import "testing"

func TestLabel(t *testing.T) {
	got := Label("550e8400-e29b-41d4-a716-446655440000")
	want := "550e8400_e29b_41d4_a716_446655440000"
	if got != want {
		t.Errorf("Label = %q, want %q", got, want)
	}
	if got := Label("nohyphens"); got != "nohyphens" {
		t.Errorf("Label(%q) = %q, want it unchanged", "nohyphens", got)
	}
}

func TestChild_Root(t *testing.T) {
	got, err := Child("", "abc-def")
	if err != nil {
		t.Fatalf("Child: %v", err)
	}
	if got != "abc_def" {
		t.Errorf("Child(\"\", \"abc-def\") = %q, want abc_def", got)
	}
}

func TestChild_Nested(t *testing.T) {
	got, err := Child("root.acme", "abc-def")
	if err != nil {
		t.Fatalf("Child: %v", err)
	}
	if got != "root.acme.abc_def" {
		t.Errorf("Child = %q, want root.acme.abc_def", got)
	}
}

func TestChild_Errors(t *testing.T) {
	if _, err := Child("bad path!", "abc"); err == nil {
		t.Error("Child should reject an invalid parent path")
	}
	if _, err := Child("", "has.dot"); err == nil {
		t.Error("Child should reject an id that is not a valid label")
	}
}

func TestValid(t *testing.T) {
	cases := map[string]bool{
		"":              true,
		"root":          true,
		"root.acme.eng": true,
		"a_b.c1.d":      true,
		"root..eng":     false, // empty label
		"root.acme.":    false, // trailing dot
		"bad path":      false, // space
		"has-hyphen":    false, // hyphen not allowed in a label
	}
	for path, want := range cases {
		if got := Valid(path); got != want {
			t.Errorf("Valid(%q) = %v, want %v", path, got, want)
		}
	}
}

// TestChildSatisfiesValid exercises the package invariant: a path Child
// builds is one Valid accepts.
func TestChildSatisfiesValid(t *testing.T) {
	p, err := Child("org.team", "9f8e-7d6c-1111")
	if err != nil {
		t.Fatalf("Child: %v", err)
	}
	if !Valid(p) {
		t.Errorf("Child returned %q, which Valid rejects", p)
	}
}
