package source

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestFolderDriverListRespectsDefaults(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "inputs/button.go", "package inputs")
	writeFile(t, root, "docs/kb/index.md", "# kb")
	writeFile(t, root, "docs/kb/shot.png", "\x89PNG")
	writeFile(t, root, "vendor/dep/dep.go", "package dep")
	writeFile(t, root, ".garnish-git/other/page.md", "# not ours")
	writeFile(t, root, "testdata/fixture.go", "package testdata")

	d := NewFolderDriver(Spec{
		ID: "s", Driver: DriverFolder, Location: map[string]string{"path": root},
	}.WithDefaults())

	items, err := d.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range items {
		got = append(got, it.ID)
	}
	sort.Strings(got)

	want := []string{"docs/kb/index.md", "inputs/button.go"}
	if len(got) != len(want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("listed %v, want %v", got, want)
		}
	}
}

func TestFolderDriverVersionTracksEdits(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "a.md", "one")

	d := NewFolderDriver(Spec{
		ID: "s", Driver: DriverFolder, Location: map[string]string{"path": root},
	}.WithDefaults())

	first, err := d.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 1 || first[0].Version == "" {
		t.Fatalf("want one item with a version, got %+v", first)
	}

	writeFile(t, root, "a.md", "one plus more")
	second, err := d.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second[0].Version == first[0].Version {
		t.Error("version unchanged after an edit — the sync would skip the re-read")
	}
}

func TestFolderDriverReadRefusesEscape(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "a.md", "inside")

	d := NewFolderDriver(Spec{
		ID: "s", Driver: DriverFolder, Location: map[string]string{"path": root},
	}.WithDefaults())

	if _, err := d.Read(context.Background(), "../../etc/passwd"); err == nil {
		t.Fatal("a traversing id should be refused")
	}
	got, err := d.Read(context.Background(), "a.md")
	if err != nil || string(got) != "inside" {
		t.Fatalf("Read(a.md) = %q, %v", got, err)
	}
}
