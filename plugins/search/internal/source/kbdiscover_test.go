package source

import (
	"os"
	"path/filepath"
	"testing"
)

// mkKBRoot builds a temp checkout root: each name in withKB gets a docs/kb
// tree, each name in bare gets an empty directory.
func mkKBRoot(t *testing.T, withKB, bare []string) string {
	t.Helper()
	root := t.TempDir()
	for _, name := range withKB {
		if err := os.MkdirAll(filepath.Join(root, name, "docs", "kb"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range bare {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestDiscoverKBReposFindsTrees(t *testing.T) {
	root := mkKBRoot(t, []string{"ariadne", "glimmer"}, []string{"empty", ".hidden"})
	specs, err := DiscoverKBRepos(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 2 {
		t.Fatalf("discovered %d specs, want 2", len(specs))
	}
	if specs[0].ID != "kb-ariadne" || specs[1].ID != "kb-glimmer" {
		t.Errorf("ids = %q, %q, want kb-ariadne, kb-glimmer", specs[0].ID, specs[1].ID)
	}
	s := specs[0]
	if s.Driver != DriverFolder {
		t.Errorf("driver = %q, want folder", s.Driver)
	}
	if s.Origin != OriginKBAuto {
		t.Errorf("origin = %q, want %q", s.Origin, OriginKBAuto)
	}
	if got := s.Location["path"]; got != filepath.Join(root, "ariadne", "docs", "kb") {
		t.Errorf("path = %q", got)
	}
	if len(s.Types) != 1 || s.Types[".md"] != "markdown" {
		t.Errorf("types = %v, want markdown only", s.Types)
	}
	if s.Interval != DefaultInterval {
		t.Errorf("interval = %v, want the default", s.Interval)
	}
}

func TestDiscoverKBReposSkipsLinkedWorktrees(t *testing.T) {
	root := mkKBRoot(t, []string{"glimmer", "glimmer-plan-task-1", "glimmer-plan-task-1-base"}, nil)
	// A main checkout has a .git directory; a linked worktree has a .git
	// file holding a gitdir pointer. Only the main checkout is a source.
	if err := os.MkdirAll(filepath.Join(root, "glimmer", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, wt := range []string{"glimmer-plan-task-1", "glimmer-plan-task-1-base"} {
		gitdir := "gitdir: " + filepath.Join(root, "glimmer", ".git", "worktrees", wt) + "\n"
		if err := os.WriteFile(filepath.Join(root, wt, ".git"), []byte(gitdir), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	specs, err := DiscoverKBRepos(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 1 || specs[0].ID != "kb-glimmer" {
		t.Errorf("got %v, want only kb-glimmer (worktrees skipped)", specs)
	}
}

func TestDiscoverKBReposSkipsCoveredTrees(t *testing.T) {
	root := mkKBRoot(t, []string{"ariadne", "glimmer"}, nil)
	covered := []string{filepath.Join(root, "glimmer")}
	specs, err := DiscoverKBRepos(root, covered)
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 1 || specs[0].ID != "kb-ariadne" {
		t.Errorf("got %v, want only kb-ariadne", specs)
	}
}

func TestDiscoverKBReposSkipsNestedCoveredTrees(t *testing.T) {
	root := mkKBRoot(t, []string{"glimmer"}, nil)
	// A declared source on an ancestor of the kb tree covers it too.
	specs, err := DiscoverKBRepos(root, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(specs) != 0 {
		t.Errorf("got %v, want none (covered by ancestor)", specs)
	}
}

func TestDiscoverKBReposEmptyAndMissing(t *testing.T) {
	for _, roots := range []string{"", "   ", ",,"} {
		specs, err := DiscoverKBRepos(roots, nil)
		if err != nil {
			t.Fatalf("DiscoverKBRepos(%q): %v", roots, err)
		}
		if len(specs) != 0 {
			t.Errorf("DiscoverKBRepos(%q) = %d specs, want none", roots, len(specs))
		}
	}
	// A root that cannot be listed is skipped, not failed.
	specs, err := DiscoverKBRepos(filepath.Join(t.TempDir(), "no-such-dir"), nil)
	if err != nil {
		t.Fatalf("missing root: %v", err)
	}
	if len(specs) != 0 {
		t.Errorf("missing root = %d specs, want none", len(specs))
	}
}
