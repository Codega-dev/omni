package migration

import (
	"strings"
	"testing"

	"example.com/omni/gen/parser"
)

func TestRequiredExtensions_Vector(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`
table Chunks {
  id        uuid pk
  embedding vector(768)
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := RequiredExtensions(s)
	want := []string{"vector"}
	if !equalSlice(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestGenerate_VectorColumn(t *testing.T) {
	s, err := parser.Parse("t.dsl", []byte(`
table Chunks {
  id        uuid pk default(gen_random_uuid())
  embedding vector(768)
}
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	hcl := string(Generate(s)[0].Content)
	wants := []string{
		`type = sql("vector(768)")`,
		`index "chunks_embedding_hnsw"`,
		`type    = HNSW`,
		`vector_cosine_ops`,
	}
	for _, w := range wants {
		if !strings.Contains(hcl, w) {
			t.Errorf("missing %q in:\n%s", w, hcl)
		}
	}
}

func equalSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
