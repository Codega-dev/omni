package main

import "testing"

func TestSliceLines(t *testing.T) {
	const src = "one\ntwo\nthree\nfour"
	for _, tc := range []struct {
		name       string
		start, end int
		want       string
	}{
		{"middle range", 2, 3, "two\nthree"},
		{"single line", 1, 1, "one"},
		{"whole file", 1, 4, src},
		// A stale line range should give less text, never an error.
		{"end past EOF clamps", 3, 99, "three\nfour"},
		{"start below 1 clamps", 0, 2, "one\ntwo"},
		{"start past EOF is empty", 99, 100, ""},
		{"inverted range is empty", 3, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sliceLines(src, tc.start, tc.end); got != tc.want {
				t.Errorf("sliceLines(%d,%d) = %q, want %q", tc.start, tc.end, got, tc.want)
			}
		})
	}
}

func TestDocVisibleTo(t *testing.T) {
	caller := []string{"*", "user:u1", "group:g1"}
	for _, tc := range []struct {
		name string
		doc  []string
		want bool
	}{
		// No principals means the document inherits its repo's visibility,
		// which the caller has already cleared.
		{"empty inherits repo visibility", nil, true},
		{"matching user", []string{"user:u1"}, true},
		{"matching group", []string{"group:g1"}, true},
		{"public marker", []string{"*"}, true},
		{"no overlap", []string{"user:u2", "group:g9"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := docVisibleTo(tc.doc, caller); got != tc.want {
				t.Errorf("docVisibleTo(%v) = %v, want %v", tc.doc, got, tc.want)
			}
		})
	}
}

func TestFenceLangFor(t *testing.T) {
	for _, tc := range []struct {
		sourceType, path, want string
	}{
		{"go", "a/b.go", "go"},
		{"length", "a/b.py", "py"},
		{"length", "a/b", ""},
		// A markdown body carries its own fences; a fenced wrapper would
		// close early, so it stays plain.
		{"markdown", "a/b.md", ""},
	} {
		if got := fenceLangFor(tc.sourceType, tc.path); got != tc.want {
			t.Errorf("fenceLangFor(%q,%q) = %q, want %q", tc.sourceType, tc.path, got, tc.want)
		}
	}
}
