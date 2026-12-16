package main

import (
	"os"
	"testing"
)

func TestParseTimescaleVersion(t *testing.T) {
	for _, c := range []struct {
		name, in, want string
		bad            bool
	}{
		{name: "present", in: "COPY _timescaledb_catalog.metadata (key, value, include_in_telemetry) FROM stdin;\nexported_uuid\tabc\tt\ntimescaledb_version\t2.32.0\tt\n\\.\n", want: "2.32.0"},
		{name: "no timescale", in: "--\n-- PostgreSQL database dump\n--\n"},
		{name: "not a version", in: "timescaledb_version\t2.32.0'; DROP\tt\n", bad: true},
	} {
		got, err := parseTimescaleVersion([]byte(c.in))
		if got != c.want || (err != nil) != c.bad {
			t.Errorf("%s: got %q, %v", c.name, got, err)
		}
	}
}

func TestNewerVersion(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"2.32.3", "2.32.0", true}, {"2.32.0", "2.32.3", false}, {"2.32.0", "2.32.0", false}, {"2.100.0", "2.32.9", true}} {
		if got := newerVersion(c.a, c.b); got != c.want {
			t.Errorf("newerVersion(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

// TestRestoreDrill restores a real dump into a real server, for use on an
// appliance: OMNI_RESTORE_DRILL names the dump file, and the database it
// creates is omni_drill.
func TestRestoreDrill(t *testing.T) {
	path := os.Getenv("OMNI_RESTORE_DRILL")
	if path == "" {
		t.Skip("set OMNI_RESTORE_DRILL to a dump file to run")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := cfg
	t.Cleanup(func() { cfg = old })
	cfg.PGHost, cfg.PGUser, cfg.PGDatabase = "/var/run/postgresql", "postgres", "omni_drill"
	if err := performRestore(data); err != nil {
		t.Fatal(err)
	}
}
