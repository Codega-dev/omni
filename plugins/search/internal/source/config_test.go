package source

import (
	"testing"
	"time"
)

func TestParseConfigFolderSources(t *testing.T) {
	specs, err := ParseConfig(
		"folder:/srv/checkouts/glimmer, folder:/srv/checkouts/omni , folder:/srv/checkouts/garnish")
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 3 {
		t.Fatalf("parsed %d specs, want 3", len(specs))
	}
	want := []string{"code-glimmer", "code-omni", "code-garnish"}
	for i, spec := range specs {
		if spec.ID != want[i] {
			t.Errorf("spec %d id = %q, want %q", i, spec.ID, want[i])
		}
		if spec.Driver != DriverFolder {
			t.Errorf("spec %d driver = %q", i, spec.Driver)
		}
		if spec.Origin != OriginConfig {
			t.Errorf("spec %d origin = %q, want config", i, spec.Origin)
		}
		if spec.Interval != DefaultInterval {
			t.Errorf("spec %d interval = %v, want the default", i, spec.Interval)
		}
	}
	if got := specs[0].Location["path"]; got != "/srv/checkouts/glimmer" {
		t.Errorf("path = %q", got)
	}
}

func TestParseConfigOptionsAndExplicitID(t *testing.T) {
	specs, err := ParseConfig("kb=git:docs/kb;worktree=main;interval=30m")
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 1 {
		t.Fatalf("parsed %d specs, want 1", len(specs))
	}
	s := specs[0]
	if s.ID != "kb" {
		t.Errorf("id = %q, want the explicit kb", s.ID)
	}
	if s.Driver != DriverGit {
		t.Errorf("driver = %q", s.Driver)
	}
	if s.Location["subpath"] != "docs/kb" {
		t.Errorf("subpath = %q", s.Location["subpath"])
	}
	if s.Location["worktree"] != "main" {
		t.Errorf("worktree = %q", s.Location["worktree"])
	}
	if s.Interval != 30*time.Minute {
		t.Errorf("interval = %v, want 30m", s.Interval)
	}
}

func TestParseConfigDerivesGitIDs(t *testing.T) {
	specs, err := ParseConfig("git:docs/kb, git:")
	if err != nil {
		t.Fatal(err)
	}
	if specs[0].ID != "code-kb" {
		t.Errorf("subpath id = %q, want code-kb", specs[0].ID)
	}
	if specs[1].ID != "code-git" {
		t.Errorf("whole-repo id = %q, want code-git", specs[1].ID)
	}
}

// A Windows path in the value would come from an operator configuring the
// plugin from the wrong side of a WSL boundary. Deriving the id must at least
// not mangle it into nonsense.
func TestParseConfigDerivesIDFromWindowsPath(t *testing.T) {
	specs, err := ParseConfig(`folder:C:\Users\ricoc\Documents\src\glimmer`)
	if err != nil {
		t.Fatal(err)
	}
	if specs[0].ID != "code-glimmer" {
		t.Errorf("id = %q, want code-glimmer", specs[0].ID)
	}
}

func TestParseConfigRejectsBadInput(t *testing.T) {
	cases := map[string]string{
		"no driver prefix":   "/srv/checkouts/glimmer",
		"unknown driver":     "svn:/srv/x",
		"folder with none":   "folder:",
		"malformed option":   "folder:/srv/x;nonsense",
		"bad interval":       "folder:/srv/x;interval=soon",
		"duplicate ids":      "folder:/a/glimmer, folder:/b/glimmer",
		"duplicate explicit": "x=folder:/a, x=folder:/b",
	}
	for name, raw := range cases {
		if _, err := ParseConfig(raw); err == nil {
			t.Errorf("%s: ParseConfig(%q) should have failed", name, raw)
		}
	}
}

func TestParseConfigEmptyIsNoSources(t *testing.T) {
	for _, raw := range []string{"", "   ", ",,"} {
		specs, err := ParseConfig(raw)
		if err != nil {
			t.Fatalf("ParseConfig(%q): %v", raw, err)
		}
		if len(specs) != 0 {
			t.Errorf("ParseConfig(%q) = %d specs, want none", raw, len(specs))
		}
	}
}
