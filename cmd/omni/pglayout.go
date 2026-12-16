package main

// PostgreSQL layout, the shared half.
//
// The distro-specific names (the major version, the bin dir, the data dir,
// the setup command, the unit name, the config file paths, the cluster init)
// live in pglayout_rpm.go behind the build tag !deb; a Debian port supplies
// the same names in pglayout_deb.go. Provision and every other caller in
// cmd/omni build paths and unit names from those names; nothing else in
// cmd/omni spells a data dir, a setup command, or a unit name.

// pgVersionFile reports whether a cluster exists at dir (a PG_VERSION file
// means initdb already ran there).
func pgVersionFile(dir string) string { return dir + "/PG_VERSION" }

// pgBin resolves a PostgreSQL binary against the distro's bin dir, falling
// back to $PATH when the box has no such install (dev workstations run the
// distro PostgreSQL or none at all). A dump from an older client against the
// 18 server fails, so production must always hit the PGDG binary first.
func pgBin(name string) string {
	if fileExists(pgBinDir + "/" + name) {
		return pgBinDir + "/" + name
	}
	return name
}
