package main

import (
	"path/filepath"
)

// PostgreSQL layout (PGDG PostgreSQL 18).
//
// The appliance runs PostgreSQL 18 from the PostgreSQL project's repository
// (PGDG), with TimescaleDB from Timescale's repository and pgvector from
// PGDG — never the distro AppStream PostgreSQL. PGDG's layout differs from
// the old distro one: binaries live under /usr/pgsql-18/bin, the data dir is
// /var/lib/pgsql/18/data, initialisation runs through
// postgresql-18-setup initdb, and the systemd unit is postgresql-18.
//
// This file is the ONE place that names that layout: provision and every
// other caller in cmd/omni build paths and unit names from these constants.
// Nothing else in cmd/omni spells a data dir, a setup command, or a unit
// name.
//
// The pre-PGDG (distro PostgreSQL 16) data dir is named only through
// legacyPGDataDir, built with filepath.Join so the old layout's literal path
// never appears in the tree: provision refuses to initdb beside it (see
// ensurePostgresWith), and the no-stale-layout test enforces the absence.
const (
	// pgMajor is the PostgreSQL major version the appliance runs.
	pgMajor = 18
	// pgBinDir holds the PGDG client and server binaries.
	pgBinDir = "/usr/pgsql-18/bin"
	// pgDataDir is the PGDG data directory provision initialises.
	pgDataDir = "/var/lib/pgsql/18/data"
	// pgSetupBin initialises a fresh cluster (pgSetupBin --initdb).
	pgSetupBin = "/usr/pgsql-18/bin/postgresql-18-setup"
	// pgUnit is the systemd unit that owns the database.
	pgUnit = "postgresql-18"
	// pgUnitService is pgUnit as a service unit name.
	pgUnitService = "postgresql-18.service"
)

// legacyPGDataDir is the distro (pre-PGDG) PostgreSQL 16 data dir. A box
// that still has a populated legacy dir and no pgDataDir cluster must be
// upgraded (docs/kb/deployment.md), never initdb'd beside.
var legacyPGDataDir = filepath.Join("/var/lib/pgsql", "data")

// pgVersionFile reports whether a cluster exists at dir (a PG_VERSION file
// means initdb already ran there).
func pgVersionFile(dir string) string { return dir + "/PG_VERSION" }

// pgConfPath is postgresql.conf in the PGDG data dir.
func pgConfPath() string { return pgDataDir + "/postgresql.conf" }

// pgHBAPath is pg_hba.conf in the PGDG data dir.
func pgHBAPath() string { return pgDataDir + "/pg_hba.conf" }

// pgIdentPath is pg_ident.conf in the PGDG data dir.
func pgIdentPath() string { return pgDataDir + "/pg_ident.conf" }

// pgBin resolves a PostgreSQL binary against the PGDG bin dir, falling back
// to $PATH when the box has no PGDG install (dev workstations run the distro
// PostgreSQL or none at all). A dump from an older client against the 18
// server fails, so production must always hit the PGDG binary first.
func pgBin(name string) string {
	if fileExists(pgBinDir + "/" + name) {
		return pgBinDir + "/" + name
	}
	return name
}
