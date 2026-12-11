package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadDopplerToken(t *testing.T) {
	dir := t.TempDir()
	if tok, err := readDopplerToken(filepath.Join(dir, "absent")); err != nil || tok != "" {
		t.Fatalf("a missing token file must mean no token, got %q, %v", tok, err)
	}
	p := filepath.Join(dir, "doppler.token")
	if err := os.WriteFile(p, []byte("dp.st.prd.abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tok, err := readDopplerToken(p); err != nil || tok != "dp.st.prd.abc" {
		t.Fatalf("token = %q, %v; want the trimmed file contents", tok, err)
	}
}

// DOPPLER_TOKEN in the provisioner's environment is not a token source: with
// no token file, ensureSecrets writes nothing and never runs doppler.
func TestEnsureSecretsIgnoresEnvironmentToken(t *testing.T) {
	old := dopplerTokenPath
	dopplerTokenPath = filepath.Join(t.TempDir(), "doppler.token")
	t.Cleanup(func() { dopplerTokenPath = old })
	t.Setenv("DOPPLER_TOKEN", "dp.st.env.should-be-ignored")
	t.Setenv("PATH", t.TempDir()) // a doppler lookup would fail loudly

	m, err := ensureSecrets(context.Background())
	if err != nil || m != nil {
		t.Fatalf("ensureSecrets = %v, %v; want nil, nil without a token file", m, err)
	}
}

// The token reaches the doppler CLI through the child's environment only, and
// replaces anything the provisioner inherited.
func TestDopplerDownloadCmdCarriesFileToken(t *testing.T) {
	t.Setenv("DOPPLER_TOKEN", "dp.st.env.inherited")
	cmd := dopplerDownloadCmd(context.Background(), "dp.st.prd.from-file")
	var got []string
	for _, kv := range cmd.Env {
		if strings.HasPrefix(kv, "DOPPLER_TOKEN=") {
			got = append(got, kv)
		}
	}
	if len(got) != 1 || got[0] != "DOPPLER_TOKEN=dp.st.prd.from-file" {
		t.Fatalf("child DOPPLER_TOKEN entries = %v, want exactly the file token", got)
	}
	if os.Getenv("DOPPLER_TOKEN") != "dp.st.env.inherited" {
		t.Error("building the command must not change the provisioner's own environment")
	}
}
