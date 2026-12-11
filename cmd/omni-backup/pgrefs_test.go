package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoStalePostgresLayout is the PGDG-18 gate: no file under packaging/ or
// cmd/ may still name the distro layout — the bare setup command, the old
// distro data dir, or the old distro Requires. (The needles are built by
// concatenation so this file itself does not contain them.)
func TestNoStalePostgresLayout(t *testing.T) {
	bareSetup := "postgresql-" + "setup"
	oldDataDir := "/var/lib/pgsql" + "/data"
	oldRequires := "Requires: postgresql >" + "="
	needles := []string{bareSetup, oldDataDir, oldRequires}

	// pgBinDir-adjacent names that must NOT trip the gate: the PGDG setup
	// binary and the PGDG data dir contain lookalike substrings but never
	// the needles above (postgresql-18-setup, /var/lib/pgsql/18/data).
	roots := []string{filepath.Join("..", "..", "packaging"), filepath.Join("..", "..", "cmd")}
	for _, root := range roots {
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, n := range needles {
				if strings.Contains(string(raw), n) {
					t.Errorf("%s still names %q", path, n)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", root, err)
		}
	}
}
