package db

import "testing"

func TestVectorVersionOK(t *testing.T) {
	for v, want := range map[string]bool{
		"0.8.0": true, "0.8.7": true, "0.10.0": true, "0.9.1": true, "1.0.0": true, "1.2": true,
		"0.7.4": false, "0.6.2": false, "0.1.9": false, "": false, "x.y": false, "0": false,
	} {
		if got := vectorVersionOK(v); got != want {
			t.Errorf("vectorVersionOK(%q) = %v, want %v", v, got, want)
		}
	}
}
