package iniconfig

import (
	"os"
	"path/filepath"
	"testing"
)

// Pairs returns the first occurrence of each key, skips comments, strips
// quotes, and leaves the process environment alone.
func TestPairs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.ini")
	body := "; c\n# c\nINICONFIG_TEST_PORT = 9090\nINICONFIG_TEST_PORT = 1\nNAME = \"quoted\"\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INICONFIG_TEST_PORT", "7070")
	m, ok := Pairs(path)
	if !ok || m["INICONFIG_TEST_PORT"] != "9090" || m["NAME"] != "quoted" || len(m) != 2 {
		t.Fatalf("Pairs = %v, %v", m, ok)
	}
	if got := os.Getenv("INICONFIG_TEST_PORT"); got != "7070" {
		t.Errorf("Pairs wrote the environment: %q", got)
	}
	if _, ok := Pairs(filepath.Join(t.TempDir(), "missing.ini")); ok {
		t.Error("Pairs reported a missing file as read")
	}
}
