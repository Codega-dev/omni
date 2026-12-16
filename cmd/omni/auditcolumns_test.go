package main

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"example.com/omni/gen/parser"
)

// ensureAuditPartitions recreates auditevents from its own CREATE TABLE, so a
// column added to the schema must be added there too, or the first boot of a
// new server drops it.
func TestAuditPartitionedTableHasEverySchemaColumn(t *testing.T) {
	s, err := parser.ParseDir("../../schema")
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile("audit.go")
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	i := strings.Index(text, "CREATE TABLE auditevents (")
	if i < 0 {
		t.Fatal("no CREATE TABLE auditevents in audit.go")
	}
	create := text[i : i+strings.Index(text[i:], "PARTITION BY")]
	for _, f := range s.Tables["AuditEvents"].Fields {
		if !regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(f.Name) + ` `).MatchString(create) {
			t.Errorf("column %s of AuditEvents is missing from the partitioned table", f.Name)
		}
	}
}
