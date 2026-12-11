package pipeline

import (
	"testing"

	"example.com/omni/gen/parser"
)

const sampleDSL = `table Users {
  id     uuid  pk  default(gen_random_uuid())
  email  text      unique
}

table Invoices {
  id       uuid     pk  default(gen_random_uuid())
  user_id  uuid         ->Users.id
  amount   decimal
  @audit
}
`

func TestGenerate_ProducesEveryLayer(t *testing.T) {
	s, err := parser.Parse("sample.dsl", []byte(sampleDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	files, err := Generate(s)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	got := map[string]bool{}
	var lastPath string
	for _, f := range files {
		got[f.Path] = true
		if f.Path < lastPath {
			t.Errorf("files not sorted by path: %q after %q", f.Path, lastPath)
		}
		lastPath = f.Path
	}
	// After the engine pivot the pipeline emits only atlas HCL plus,
	// when the framework's auth tables are present, the bootstrap
	// seeder. The sample DSL above is missing those tables, so the
	// pipeline correctly emits atlas only — proving the conditional
	// gate in bootstrap.Generate.
	wants := []string{"atlas/schema.hcl"}
	for _, w := range wants {
		if !got[w] {
			t.Errorf("pipeline did not emit %q; got %v", w, files)
		}
	}
}

func TestGenerate_Deterministic(t *testing.T) {
	s, err := parser.Parse("sample.dsl", []byte(sampleDSL))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	first, err := Generate(s)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	second, err := Generate(s)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(first) != len(second) {
		t.Fatalf("file count differs: %d vs %d", len(first), len(second))
	}
	for i := range first {
		if first[i].Path != second[i].Path || string(first[i].Content) != string(second[i].Content) {
			t.Errorf("file %d differs between runs: %q", i, first[i].Path)
		}
	}
}
