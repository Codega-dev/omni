package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"example.com/omni/gen/migration"
)

// TestControlPlaneTablesAreExempt: every table this package creates itself
// must be exempt from schema introspection.
//
// The failure it guards against is silent and destructive. A server-owned
// table the DSL does not describe looks, to the migration differ, exactly like
// a table someone deleted from the schema — so every plan against a live
// database proposes dropping it, and the drop only shows up when an operator
// reads a plan carefully or applies with allowDestructive. That is how
// schema_fragments arrived: the table was added, the exemption was not, and
// the very next plan wanted to DROP TABLE schema_fragments CASCADE.
//
// Scanning the source rather than listing the tables again is deliberate: a
// second hand-maintained list would drift the same way the first one did.
func TestControlPlaneTablesAreExempt(t *testing.T) {
	exempt := map[string]bool{}
	for _, name := range migration.ControlPlaneTables {
		exempt[name] = true
	}

	// `create table if not exists <name>` in this package's own DDL constants.
	re := regexp.MustCompile(`(?i)create\s+table\s+if\s+not\s+exists\s+([a-z_][a-z0-9_]*)`)
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{} // table → file that creates it
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(".", name))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(body), -1) {
			found[strings.ToLower(m[1])] = name
		}
	}
	if len(found) == 0 {
		t.Fatal("found no server-owned CREATE TABLE statements — the scan is broken, not the code")
	}
	for table, file := range found {
		if !exempt[table] {
			t.Errorf("%s creates table %q but it is not in migration.ControlPlaneTables — "+
				"every plan against a live database will propose dropping it", file, table)
		}
	}
}
