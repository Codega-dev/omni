// Package schema_test pins the compliance-trail shape: the AuditEvents
// table the GUI binds like any other data, with the server as sole
// writer. See schema/core-audit.dsl and cmd/omni/audit.go (plugin
// boundary, partitioning, retention).
package schema_test

import (
	"strings"
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/migration"
	"example.com/omni/gen/parser"
)

func auditEventsTable(t *testing.T) ir.TableDef {
	t.Helper()
	s, err := parser.ParseDir(".")
	if err != nil {
		t.Fatalf("schema does not parse: %v", err)
	}
	tbl, ok := s.Tables["AuditEvents"]
	if !ok {
		t.Fatal("no AuditEvents table in the schema — the compliance trail is engine core, see core-audit.dsl")
	}
	return tbl
}

// TestAuditEvents_Columns pins the trail's column contract: the sort
// key, the actor/resource/result/origin vocabulary, and the redacted
// snapshot payloads. The server's INSERT names these literally — drop
// or rename one and every trail write fails into log-and-continue,
// which nothing else would fail loudly about.
func TestAuditEvents_Columns(t *testing.T) {
	tbl := auditEventsTable(t)
	byName := map[string]*ir.FieldDef{}
	for i := range tbl.Fields {
		byName[tbl.Fields[i].Name] = &tbl.Fields[i]
	}
	for _, name := range []string{
		"id", "occurred_at", "actor_id", "actor_kind", "actor_name",
		"action", "resource_type", "resource_id", "group_id",
		"before", "after", "result", "message", "source", "request_ip", "origin",
	} {
		if _, ok := byName[name]; !ok {
			t.Errorf("AuditEvents has no %s column", name)
		}
	}
	if f := byName["occurred_at"]; f != nil && !f.Sortable {
		t.Error("AuditEvents.occurred_at must be sort (partition key + forensic order)")
	}
	if f := byName["result"]; f != nil && f.Default != "'ok'" {
		t.Errorf("AuditEvents.result default = %q, want 'ok'", f.Default)
	}
	if f := byName["origin"]; f != nil && f.Default != "'engine'" {
		t.Errorf("AuditEvents.origin default = %q, want 'engine' (v2 plugin-annotated reserves the column)", f.Default)
	}
	for _, name := range []string{"actor_id", "resource_id", "before", "after", "message", "source", "request_ip"} {
		if f := byName[name]; f != nil && !f.Nullable {
			t.Errorf("AuditEvents.%s must be nullable", name)
		}
	}
}

// TestAuditEvents_ViaID pins the delegated-actor column: the plugin that
// wrote for the actor under a delegated token. Nullable (every other row has
// none, and boot self-migrate adds a nullable column without a backup) and
// filterable (an auditor asks "what did plugin X do for whom").
func TestAuditEvents_ViaID(t *testing.T) {
	tbl := auditEventsTable(t)
	for i := range tbl.Fields {
		f := &tbl.Fields[i]
		if f.Name != "via_id" {
			continue
		}
		if f.Type.Base != "text" {
			t.Errorf("AuditEvents.via_id type = %q, want text", f.Type.Base)
		}
		if !f.Nullable {
			t.Error("AuditEvents.via_id must be nullable")
		}
		if !f.Filterable {
			t.Error("AuditEvents.via_id must be filter")
		}
		return
	}
	t.Fatal("AuditEvents has no via_id column — the engine's INSERT names it")
}

// TestAuditEvents_MigratesCleanly is the DSL golden: the new table
// flows through the desired-state builder (what self-migrate applies
// on boot) with its columns, PK, and forensic indexes.
func TestAuditEvents_MigratesCleanly(t *testing.T) {
	s, err := parser.ParseDir(".")
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	desired := migration.BuildDesired(s)
	var found *migration.Table
	for i := range desired.Tables {
		if desired.Tables[i].Name == "auditevents" {
			found = &desired.Tables[i]
			break
		}
	}
	if found == nil {
		t.Fatal("desired state has no auditevents table — self-migrate would never create it")
	}
	for _, col := range []string{"id", "occurred_at", "action", "resource_type", "result", "origin"} {
		has := false
		for _, c := range found.Columns {
			if c.Name == col {
				has = true
				break
			}
		}
		if !has {
			t.Errorf("desired auditevents missing column %q", col)
		}
	}
	if found.PrimaryKey == nil {
		t.Error("desired auditevents has no primary key")
	}
}

// TestAuditEvents_NoGINOnSnapshots enforces the indexing constraint in
// both emitters: forensic reads go by resource/time, and a GIN index
// on append-only JSONB is pure write-amplification cost.
func TestAuditEvents_NoGINOnSnapshots(t *testing.T) {
	s, err := parser.ParseDir(".")
	if err != nil {
		t.Fatalf("ParseDir: %v", err)
	}
	desired := migration.BuildDesired(s)
	for i := range desired.Tables {
		tbl := &desired.Tables[i]
		if tbl.Name != "auditevents" {
			continue
		}
		for _, idx := range tbl.Indexes {
			if idx.Method != "gin" {
				continue
			}
			for _, c := range idx.Columns {
				if c.Name == "before" || c.Name == "after" {
					t.Errorf("desired auditevents has GIN index %q on %q — forbidden", idx.Name, c.Name)
				}
			}
		}
	}
	hcl := string(migration.Generate(s)[0].Content)
	seg := hcl
	if i := strings.Index(hcl, `table "auditevents"`); i >= 0 {
		seg = hcl[i:]
		if j := strings.Index(seg[1:], "\ntable "); j >= 0 {
			seg = seg[:j+1]
		}
	} else {
		t.Fatal("atlas HCL has no auditevents table")
	}
	if strings.Contains(seg, "auditevents_before_gin") || strings.Contains(seg, "auditevents_after_gin") {
		t.Error("atlas HCL emits a GIN index on auditevents.before/after — forbidden")
	}
}

// TestAuditEvents_NotSelfCapturing: the trail never audits itself —
// status reads never mutate, and a self-write would recurse. No
// @scoped (no tenant FK — history outlives groups), no @audited.
func TestAuditEvents_NotSelfCapturing(t *testing.T) {
	tbl := auditEventsTable(t)
	if tbl.Directives.Scoped {
		t.Error("AuditEvents must not be @scoped — audit history outlives groups")
	}
	if tbl.Directives.Audited {
		t.Error("AuditEvents must not be @audited — viewing the trail must write nothing")
	}
}

// TestAuditedDirective_Parses pins the new directive alongside
// @timestamps/@retain: @audited gates READ capture, default off.
func TestAuditedDirective_Parses(t *testing.T) {
	s, err := parser.Parse("audited-test", []byte(`
table Plain {
  id uuid pk
}
table Watched {
  id uuid pk
  @audited
}
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if s.Tables["Plain"].Directives.Audited {
		t.Error("Plain carries @audited without declaring it — read capture must default off")
	}
	if !s.Tables["Watched"].Directives.Audited {
		t.Error("Watched declares @audited but Directives.Audited is false")
	}
}
