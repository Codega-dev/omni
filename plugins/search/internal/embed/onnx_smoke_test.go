//go:build cgo

package embed

import (
	"os"
	"testing"
)

// TestONNXSmoke is an opt-in integration check of the in-process embedder
// against real model files: set SMOKE_MODEL_DIR (and ORT_LIB_PATH if the
// runtime isn't at a default path) to run it.
func TestONNXSmoke(t *testing.T) {
	dir := os.Getenv("SMOKE_MODEL_DIR")
	if dir == "" {
		t.Skip("SMOKE_MODEL_DIR unset")
	}
	e, err := NewONNXEmbedder(dir, os.Getenv("ORT_LIB_PATH"))
	if err != nil {
		t.Fatal(err)
	}
	vecs, err := e.Embed([]string{"hello world", "alert widget variants"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 2 {
		t.Fatalf("got %d vectors, want 2", len(vecs))
	}
	for i, v := range vecs {
		if len(v) != Dims {
			t.Fatalf("vector %d has %d dims, want %d", i, len(v), Dims)
		}
	}
}
