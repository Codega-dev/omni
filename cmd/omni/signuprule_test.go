package main

import "testing"

// TestValidSignupAddress: --email takes one address with text on both sides
// of exactly one @; --domain values (no @) never pass, whatever their shape.
func TestValidSignupAddress(t *testing.T) {
	for _, tc := range []struct {
		addr string
		want bool
	}{
		{"alice@example.com", true},
		{"A@b.co", true},
		{"example.com", false},
		{"*", false},
		{"@example.com", false},
		{"alice@", false},
		{"a@b@c.com", false},
		{"", false},
	} {
		if got := validSignupAddress(tc.addr); got != tc.want {
			t.Errorf("validSignupAddress(%q) = %v, want %v", tc.addr, got, tc.want)
		}
	}
}
