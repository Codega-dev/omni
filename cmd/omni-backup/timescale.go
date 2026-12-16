package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// A dump holding TimescaleDB tables loads only under the exact extension
// version it was taken with. A replacement box usually has a newer one, so a
// restore puts the dump's version beside the installed one (placeTimescale),
// loads the dump under it, and then updates the extension.

// timescaleVersion is the only shape of version accepted from a dump: it
// becomes part of a package name, a file name and a SQL literal.
var timescaleVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// dumpTimescaleVersion reads the TimescaleDB version a dump was taken with
// from the extension's own metadata table in it; "" when the dump has none.
func dumpTimescaleVersion(data []byte) (string, error) {
	var stderr bytes.Buffer
	cmd := exec.Command(pgBin("pg_restore"), "-a", "-n", "_timescaledb_catalog", "-t", "metadata", "-f", "-")
	cmd.Stdin = bytes.NewReader(data)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("read the TimescaleDB version of the backup: %w: %s", err, stderr.String())
	}
	return parseTimescaleVersion(out)
}

// parseTimescaleVersion finds the timescaledb_version row in the COPY text of
// the metadata table.
func parseTimescaleVersion(sql []byte) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(sql))
	for sc.Scan() {
		f := strings.Split(sc.Text(), "\t")
		if len(f) < 2 || f[0] != "timescaledb_version" {
			continue
		}
		if !timescaleVersion.MatchString(f[1]) {
			return "", fmt.Errorf("the backup names TimescaleDB version %q, which is not a version", f[1])
		}
		return f[1], nil
	}
	return "", sc.Err()
}

// newerVersion reports whether a is a later version than b (both matched
// timescaleVersion).
func newerVersion(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(x) && i < len(y); i++ {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m > n
		}
	}
	return false
}
