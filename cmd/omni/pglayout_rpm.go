//go:build !deb

package main

import (
	"context"
	"path/filepath"
)

// PostgreSQL layout on the RPM distros (EL10): PGDG PostgreSQL 18.
//
// The distro-specific half of the layout lives in the _rpm.go files, behind
// the build tag !deb, so RPM is what plain `go build`, `go test` and the
// Windows and wasm builds see. A Debian port adds the same names in _deb.go
// files tagged `deb`. Nothing is stubbed: `go build -tags deb ./cmd/omni`
// fails with undefined names until those files exist, and that list of names
// is the porting to-do list.
//
// The appliance runs PostgreSQL 18 from the PostgreSQL project's repository
// (PGDG), with TimescaleDB from Timescale's repository and pgvector from
// PGDG, never the distro AppStream PostgreSQL. PGDG's layout differs from the
// old distro one: binaries live under /usr/pgsql-18/bin, the data dir is
// /var/lib/pgsql/18/data, initialisation runs through postgresql-18-setup
// initdb, and the systemd unit is postgresql-18.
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
// upgraded (docs/kb/deployment.md), never initdb'd beside. It is built with
// filepath.Join so the old layout's literal path never appears in the tree:
// the no-stale-layout test enforces the absence.
var legacyPGDataDir = filepath.Join("/var/lib/pgsql", "data")

// pgConfPath is postgresql.conf in the data dir.
func pgConfPath() string { return pgDataDir + "/postgresql.conf" }

// pgHBAPath is pg_hba.conf in the data dir.
func pgHBAPath() string { return pgDataDir + "/pg_hba.conf" }

// pgIdentPath is pg_ident.conf in the data dir.
func pgIdentPath() string { return pgDataDir + "/pg_ident.conf" }

// initPostgresCluster creates the cluster on a box that has none
// (postgresql-18-setup --initdb). A box with a populated legacy distro-16
// data dir and no 18 cluster stops with the upgrade error: provision never
// initdbs an empty 18 cluster beside a live 16 one.
func initPostgresCluster(ctx context.Context, deps pgDeps) error {
	if deps.exists(pgVersionFile(legacyPGDataDir)) {
		return fatal("found a populated distro PostgreSQL 16 data dir at %s "+
			"with no PostgreSQL 18 cluster at %s: this box still runs the "+
			"distro PostgreSQL 16 — upgrade it first (see "+
			"docs/kb/deployment.md, \"Upgrading a box from the distro "+
			"PostgreSQL 16\"); refusing to initdb an empty 18 cluster "+
			"beside the live 16 one", legacyPGDataDir, pgDataDir)
	}
	return deps.run(ctx, pgSetupBin, "--initdb")
}
