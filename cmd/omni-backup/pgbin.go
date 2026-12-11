package main

import "os"

// pgBinDir is the PGDG PostgreSQL 18 binary directory. The appliance installs
// its database from PGDG, so the client binaries there speak the server's
// protocol: a dump from an older client against the 18 server fails, which is
// why every pg_dump / psql / pg_restore invocation below resolves through
// pgBin instead of relying on $PATH order.
const pgBinDir = "/usr/pgsql-18/bin"

// pgBinExists is a variable (not os.Stat directly) so tests can force either
// branch without touching the filesystem.
var pgBinExists = func(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// pgBin resolves a PostgreSQL client binary: the PGDG bin dir when the file
// is present there, else the bare name from $PATH (dev workstations without
// a PGDG install).
func pgBin(name string) string {
	if pgBinExists(pgBinDir + "/" + name) {
		return pgBinDir + "/" + name
	}
	return name
}
