package plugin

import (
	"testing"
	"time"
)

// TestParseProcStat covers the awkward part of the stat format: comm
// (field 2) is parenthesised and may contain spaces and parens, so
// field counting must start after the LAST ')'.
func TestParseProcStat(t *testing.T) {
	// Kernel fields:      1  2      3 4 5 6 7 8  9  10 11 12 13 14(utime) 15(stime) ...
	const plain = "1234 (omni-git) S 1 1234 1234 0 -1 4194560 500 0 0 0 71 29 0 0 20 0 8 0 12345 1000000 250 18446744073709551615"
	utime, stime, err := parseProcStat([]byte(plain))
	if err != nil {
		t.Fatalf("plain: %v", err)
	}
	if utime != 71 || stime != 29 {
		t.Errorf("plain: utime=%d stime=%d, want 71/29", utime, stime)
	}

	// comm with spaces and a ')' inside — everything before the last ')'
	// must be ignored.
	const evil = "1234 (my evil) proc)) S 1 1234 1234 0 -1 4194560 500 0 0 0 7 3 0 0 20 0 8 0 12345 1000000 250 0"
	utime, stime, err = parseProcStat([]byte(evil))
	if err != nil {
		t.Fatalf("evil comm: %v", err)
	}
	if utime != 7 || stime != 3 {
		t.Errorf("evil comm: utime=%d stime=%d, want 7/3", utime, stime)
	}

	for name, bad := range map[string]string{
		"no-paren":    "1234 omni S 1 2 3",
		"short":       "1234 (omni) S 1 2 3",
		"non-numeric": "1234 (omni) S 1 1234 1234 0 -1 4194560 500 0 0 0 x y 0 0 20 0 8 0 1 2 3 4",
	} {
		if _, _, err := parseProcStat([]byte(bad)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestParseStatm(t *testing.T) {
	pages, err := parseStatm([]byte("2500 1250 300 50 0 900 0\n"))
	if err != nil {
		t.Fatal(err)
	}
	if pages != 1250 {
		t.Errorf("resident pages = %d, want 1250", pages)
	}
	if _, err := parseStatm([]byte("42")); err == nil {
		t.Error("single field: expected error")
	}
	if _, err := parseStatm([]byte("42 x")); err == nil {
		t.Error("non-numeric: expected error")
	}
}

// TestCPUPercent pins the delta math: ticks are USER_HZ (100/s), so 150
// ticks over 30s of wall clock is half a core.
func TestCPUPercent(t *testing.T) {
	if got := cpuPercent(150, 30*time.Second); got != 5.0 {
		t.Errorf("150 ticks / 30s = %v, want 5.0", got)
	}
	if got := cpuPercent(3000, 30*time.Second); got != 100.0 {
		t.Errorf("full core = %v, want 100", got)
	}
	if got := cpuPercent(100, 0); got != 0 {
		t.Errorf("zero elapsed = %v, want 0", got)
	}
}
