package main

import "testing"

// An unrecognised mode used to fall through both dispatch switches and return
// an empty result set with no error, which reads exactly like "nothing
// matched". The mode set and the switches have to stay in step.
func TestValidModes(t *testing.T) {
	for _, m := range []string{"hybrid", "semantic", "text", "filename"} {
		if !validModes[m] {
			t.Errorf("mode %q is dispatched by query() but rejected at the door", m)
		}
	}
	for _, m := range []string{"keyword", "bm25", "dense", "vector", "", "HYBRID"} {
		if validModes[m] {
			t.Errorf("mode %q is accepted but no dispatch branch handles it", m)
		}
	}
}
