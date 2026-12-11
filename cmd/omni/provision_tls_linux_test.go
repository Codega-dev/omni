//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Regression: the old provisioner made /etc/letsencrypt world-readable, so
// every plugin's OS user could read the TLS private key. Provisioning now
// takes those bits back.
func TestRevokeOtherAccess(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "archive", "codega.io")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "privkey1.pem")
	if err := os.WriteFile(key, []byte("k"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "live")
	if err := os.MkdirAll(link, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(key, filepath.Join(link, "privkey.pem")); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"archive", "live"} {
		if err := revokeOtherAccess(filepath.Join(root, d)); err != nil {
			t.Fatalf("revokeOtherAccess(%s): %v", d, err)
		}
	}
	for _, p := range []string{key, dir, link} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o007 != 0 {
			t.Errorf("%s still grants other access: %v", p, info.Mode().Perm())
		}
	}
	if err := revokeOtherAccess(filepath.Join(root, "missing")); err != nil {
		t.Errorf("a missing directory is not an error: %v", err)
	}
}
