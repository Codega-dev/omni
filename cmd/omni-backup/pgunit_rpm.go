//go:build !deb

package main

// pgUnitDefault is the systemd unit name of the PGDG PostgreSQL 18 server.
// A Debian port adds pgunit_deb.go with its own value, following the
// pgbin_rpm.go / timescale_rpm.go pattern.
func pgUnitDefault() string { return "postgresql-18.service" }
