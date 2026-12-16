//go:build !deb

package main

// pgBinDir is the PGDG PostgreSQL 18 binary directory on the RPM distros.
// The appliance installs its database from PGDG, so the client binaries there
// speak the server's protocol: a dump from an older client against the 18
// server fails, which is why every pg_dump / psql / pg_restore invocation
// resolves through pgBin instead of relying on $PATH order.
//
// This is the only distro-specific name in omni-backup. A Debian port adds a
// pgbin_deb.go tagged `deb`; nothing is stubbed, so `go build -tags deb`
// fails on the undefined pgBinDir until it exists.
const pgBinDir = "/usr/pgsql-18/bin"
