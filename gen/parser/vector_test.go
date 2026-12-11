package parser

import (
	"strings"
	"testing"
)

func TestParseVectorType(t *testing.T) {
	cases := []struct {
		in   string
		want int
		ok   bool
	}{
		{"vector(768)", 768, true},
		{"vector(1536)", 1536, true},
		{"vector(1)", 1, true},
		// failures
		{"vector(0)", 0, false},
		{"vector(-1)", 0, false},
		{"vector()", 0, false},
		{"vector(abc)", 0, false},
		{"vector(7.5)", 0, false},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			ft, err := parseFieldType(c.in)
			if c.ok && err != nil {
				t.Fatalf("err: %v", err)
			}
			if !c.ok {
				if err == nil {
					t.Fatalf("expected error, got %+v", ft)
				}
				return
			}
			if ft.Base != "vector" {
				t.Errorf("Base = %q, want vector", ft.Base)
			}
			if ft.VectorDim != c.want {
				t.Errorf("VectorDim = %d, want %d", ft.VectorDim, c.want)
			}
		})
	}
}

func TestParseVectorOnTable(t *testing.T) {
	src := `table Chunks {
  id        uuid       pk
  embedding vector(768)
}
`
	s, err := Parse("t.dsl", []byte(src))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	chunks := s.Tables["Chunks"]
	emb := chunks.FieldsByName["embedding"]
	if emb == nil {
		t.Fatal("embedding field missing")
	}
	if emb.Type.Base != "vector" {
		t.Errorf("Base = %q", emb.Type.Base)
	}
	if emb.Type.VectorDim != 768 {
		t.Errorf("VectorDim = %d", emb.Type.VectorDim)
	}
}

func TestParseVectorBadDim(t *testing.T) {
	src := `table Chunks {
  id        uuid       pk
  embedding vector(abc)
}
`
	_, err := Parse("t.dsl", []byte(src))
	if err == nil {
		t.Fatal("expected parse error for bad vector dim")
	}
	if !strings.Contains(err.Error(), "vector dimension") {
		t.Errorf("unexpected error: %v", err)
	}
}
