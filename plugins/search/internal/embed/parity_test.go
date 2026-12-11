package embed

import (
	"strings"
	"testing"
)

func TestParityIdenticalEmbedder(t *testing.T) {
	mean, min, err := Parity(FakeEmbedder{}, FakeEmbedder{})
	if err != nil {
		t.Fatal(err)
	}
	if mean < 0.9999 || min < 0.9999 {
		t.Fatalf("parity of an embedder against itself = mean %v min %v, want 1.0", mean, min)
	}
}

// otherEmbedder hashes a salted input: a different deterministic vector space.
type otherEmbedder struct{}

func (otherEmbedder) Embed(texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, s := range texts {
		out[i] = fakeVector("other:" + s)
	}
	return out, nil
}

func TestParityDifferentSpaceIsLow(t *testing.T) {
	mean, _, err := Parity(FakeEmbedder{}, otherEmbedder{})
	if err != nil {
		t.Fatal(err)
	}
	if mean >= ParityThreshold {
		t.Fatalf("unrelated embedders scored mean %v, want below %v", mean, ParityThreshold)
	}
}

func TestParityProbeSet(t *testing.T) {
	if len(parityProbes) < 8 {
		t.Fatalf("%d probes, want at least 8", len(parityProbes))
	}
	long := false
	for _, p := range parityProbes {
		if len(p) >= 3400 && len(p) <= 3700 {
			long = true
		}
	}
	if !long {
		t.Fatalf("no probe of about 3,500 characters (long input is %d)", len(parityLongInput))
	}
	if !strings.Contains(strings.Join(parityProbes, "\n"), "func ") {
		t.Fatal("no Go function probe")
	}
}
