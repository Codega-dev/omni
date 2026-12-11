package pipeline

import (
	"os"
	"path/filepath"
	"testing"

	"example.com/omni/gen/parser"
)

// TestGeneratedTreeMatchesDSL is the regen gate: the checked-in
// generated/ tree must be byte-identical to what Generate produces
// from the shipped schema/. There is no CI to run it yet, so the
// unit suite carries it — it fails the moment schema/ and
// generated/ disagree, telling the author to re-run the regen flow
// (devops.Apply / cmd/migrate / /schema/apply) instead of
// hand-editing generated files.
//
// Generation is deterministic (sorted output, no map-ordered
// emission), so equality here is stable, not flaky. The test reads
// the repo layout relative to this package and skips when the tree
// is absent rather than failing.
func TestGeneratedTreeMatchesDSL(t *testing.T) {
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Skipf("shipped schema not reachable: %v", err)
	}
	files, err := Generate(s)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("Generate produced no files")
	}
	for _, f := range files {
		p := filepath.Join("..", "..", "generated", filepath.FromSlash(f.Path))
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Errorf("generated file missing from the tree: %s: %v", f.Path, err)
			continue
		}
		if string(raw) != string(f.Content) {
			t.Errorf("generated/%s differs from Generate output — re-run the regen flow, do not hand-edit", f.Path)
		}
	}
}
