package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTLSCredentialDropIn(t *testing.T) {
	got := tlsCredentialDropIn("codega.io")
	for _, want := range []string{
		"[Service]\n",
		"LoadCredential=tls-cert:/etc/letsencrypt/live/codega.io/fullchain.pem\n",
		"LoadCredential=tls-key:/etc/letsencrypt/live/codega.io/privkey.pem\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("drop-in lacks %q:\n%s", want, got)
		}
	}
}

func TestRenderBackupIniPrefix(t *testing.T) {
	scoped := renderBackupIniPrefix("B2_PREFIX = backups\n", "acme.codega.io")
	if !strings.Contains(scoped, "B2_PREFIX = backups/acme.codega.io") {
		t.Errorf("unscoped prefix not rewritten:\n%s", scoped)
	}
	already := "B2_PREFIX = backups/acme.codega.io\n"
	if got := renderBackupIniPrefix(already, "acme.codega.io"); got != already {
		t.Errorf("already-scoped prefix changed:\n%s", got)
	}
	other := "B2_PREFIX = backups/other.codega.io\n"
	if got := renderBackupIniPrefix(other, "acme.codega.io"); got != other {
		t.Errorf("other-customer prefix changed:\n%s", got)
	}
}

func TestEnsureSharedPreloadTimescale(t *testing.T) {
	dir := t.TempDir()
	conf := filepath.Join(dir, "postgresql.conf")
	if err := os.WriteFile(conf, []byte("# test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	modified, err := ensureSharedPreloadTimescale(conf)
	if err != nil || !modified {
		t.Fatalf("first ensure = %v, %v; want modified", modified, err)
	}
	raw, _ := os.ReadFile(conf)
	if !strings.Contains(string(raw), "shared_preload_libraries = 'timescaledb'") {
		t.Errorf("conf lacks preload:\n%s", raw)
	}
	modified, err = ensureSharedPreloadTimescale(conf)
	if err != nil || modified {
		t.Errorf("second ensure = %v, %v; want idempotent no-op", modified, err)
	}
}
