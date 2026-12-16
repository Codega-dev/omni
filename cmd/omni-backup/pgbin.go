package main

import "os"

// pgBinDir (the distro's PostgreSQL client binary directory) is defined in
// pgbin_rpm.go, behind the build tag !deb.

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
