package main

import (
	"reflect"
	"testing"
)

// cloud-init runs commands without HOME, and the doppler CLI needs one.
func TestWithHome(t *testing.T) {
	for _, c := range []struct {
		name      string
		env, want []string
	}{
		{"missing", []string{"A=1"}, []string{"A=1", "HOME=/root"}},
		{"empty", []string{"HOME=", "A=1"}, []string{"A=1", "HOME=/root"}},
		{"set", []string{"HOME=/home/x", "A=1"}, []string{"HOME=/home/x", "A=1"}},
	} {
		if got := withHome(c.env); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
