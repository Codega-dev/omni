package main

import (
	"testing"
)

func TestExtractAllowDestructive(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"absent", nil, false},
		{"empty", []string{}, false},
		{"present", []string{"--allow-destructive"}, true},
		{"among others", []string{"--foo", "--allow-destructive", "bar"}, true},
		{"prefix only", []string{"--allow-destructiv"}, false},
		{"single dash", []string{"-allow-destructive"}, false},
		{"value form", []string{"--allow-destructive=true"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractAllowDestructive(tc.args); got != tc.want {
				t.Errorf("extractAllowDestructive(%q) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}
}
