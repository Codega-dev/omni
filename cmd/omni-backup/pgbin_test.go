package main

import "testing"

// The appliance installs PostgreSQL 18 from PGDG, whose client binaries live
// in pgBinDir; a dump from an older client against the 18 server fails, so
// resolution must prefer that dir and fall back to $PATH only when the file
// is absent there.
func TestPgBin_PrefersPGDGBinDir(t *testing.T) {
	old := pgBinExists
	t.Cleanup(func() { pgBinExists = old })

	pgBinExists = func(string) bool { return true }
	for _, name := range []string{"pg_dump", "psql", "pg_restore"} {
		if got, want := pgBin(name), pgBinDir+"/"+name; got != want {
			t.Errorf("pgBin(%q) = %q, want %q (PGDG first)", name, got, want)
		}
	}
}

func TestPgBin_FallsBackToPath(t *testing.T) {
	old := pgBinExists
	t.Cleanup(func() { pgBinExists = old })

	pgBinExists = func(string) bool { return false }
	for _, name := range []string{"pg_dump", "psql", "pg_restore"} {
		if got := pgBin(name); got != name {
			t.Errorf("pgBin(%q) = %q, want the bare %s from $PATH", name, got, name)
		}
	}
}
