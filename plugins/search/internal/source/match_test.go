package source

import "testing"

func TestMatchPath(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		// A bare name matches any segment, at any depth.
		{"vendor", "vendor/x.go", true},
		{"vendor", "a/b/vendor/x.go", true},
		{"vendor", "a/vendorish/x.go", false},
		{"node_modules", "web/node_modules/pkg/i.js", true},

		// Dot-directories: the rule that keeps a git plugin's .garnish-git
		// clone out of a folder source over the same checkout.
		{".*", ".git/config", true},
		{".*", "a/.garnish-git/docs/x.md", true},
		{".*", "docs/x.md", false},

		// Multi-segment patterns match the whole path.
		{"docs/kb/**", "docs/kb/widgets/button.md", true},
		{"docs/kb/**", "docs/other/x.md", false},
		{"docs/**/*.md", "docs/a/b/c.md", true},
		{"docs/**/*.md", "docs/a.md", true},
		{"docs/*.md", "docs/a/b.md", false},
		{"**/testdata/**", "a/b/testdata/x.go", true},

		{"", "a.md", false},
	}
	for _, c := range cases {
		if got := matchPath(c.pattern, c.path); got != c.want {
			t.Errorf("matchPath(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}

func TestSpecAcceptsAppliesExcludeThenIncludeThenType(t *testing.T) {
	s := Spec{ID: "s", Driver: DriverFolder}.WithDefaults()

	if _, ok := s.Accepts("glimmer/inputs/button.go"); !ok {
		t.Error("a .go file under no exclusion should be accepted")
	}
	if typ, _ := s.Accepts("docs/kb/index.md"); typ != "markdown" {
		t.Errorf("type %q, want markdown", typ)
	}
	if _, ok := s.Accepts("assets/shot.png"); ok {
		t.Error("an extension with no parser must not be indexed")
	}
	if _, ok := s.Accepts("vendor/dep/dep.go"); ok {
		t.Error("DefaultExclude should drop vendor")
	}
	if _, ok := s.Accepts(".garnish-git/docs/page.md"); ok {
		t.Error("DefaultExclude should drop dot-directories")
	}

	// An explicit include list narrows to it.
	only := Spec{ID: "s", Driver: DriverFolder, Include: []string{"docs/kb/**"}}.WithDefaults()
	if _, ok := only.Accepts("docs/kb/widgets/button.md"); !ok {
		t.Error("include should admit a matching path")
	}
	if _, ok := only.Accepts("glimmer/inputs/button.go"); ok {
		t.Error("include should exclude everything it does not match")
	}
}

// An explicitly empty exclude list is a decision, not an omission: it must not
// silently pick the defaults back up.
func TestWithDefaultsDistinguishesUnsetFromEmpty(t *testing.T) {
	unset := Spec{ID: "s", Driver: DriverFolder}.WithDefaults()
	if len(unset.Exclude) != len(DefaultExclude) {
		t.Fatalf("unset exclude = %v, want the defaults", unset.Exclude)
	}
	empty := Spec{ID: "s", Driver: DriverFolder, Exclude: []string{}}.WithDefaults()
	if len(empty.Exclude) != 0 {
		t.Fatalf("explicit empty exclude = %v, want none", empty.Exclude)
	}
	if _, ok := empty.Accepts("vendor/dep/dep.go"); !ok {
		t.Error("with excludes explicitly emptied, vendor should be indexed")
	}
}

func TestSpecValidate(t *testing.T) {
	if err := (Spec{Driver: DriverFolder}).Validate(); err == nil {
		t.Error("a spec with no id should fail")
	}
	if err := (Spec{ID: "s"}).Validate(); err == nil {
		t.Error("a spec with no driver should fail")
	}
	if err := (Spec{ID: "s", Driver: "wat"}).Validate(); err == nil {
		t.Error("an unknown driver should fail")
	}
	if err := (Spec{ID: "s", Driver: DriverFolder}).Validate(); err == nil {
		t.Error("the folder driver should require location.path")
	}
	if err := (Spec{ID: "s", Driver: DriverGit}).Validate(); err != nil {
		t.Errorf("the git driver should default its whole location: %v", err)
	}
}
