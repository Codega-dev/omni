package engine

import (
	"strings"
	"testing"

	"example.com/omni/gen/ir"
)

// TestBuildUpdate_BumpsUpdatedAt: every update builder moves updated_at on a
// @timestamps table, and only there.
func TestBuildUpdate_BumpsUpdatedAt(t *testing.T) {
	table := func(name string, timestamps bool) ir.TableDef {
		def := ir.TableDef{Name: name, FieldsByName: map[string]*ir.FieldDef{}}
		def.Directives.Timestamps = timestamps
		def.Fields = []ir.FieldDef{{Name: "id", PrimaryKey: true}, {Name: "body"}, {Name: "resolution"}, {Name: "updated_at"}}
		for i := range def.Fields {
			def.FieldsByName[def.Fields[i].Name] = &def.Fields[i]
		}
		return def
	}
	const bump = "updated_at = now()"
	for _, tc := range []struct {
		name   string
		table  ir.TableDef
		values map[string]any
		want   bool
	}{
		{"timestamps", table("Notes", true), map[string]any{"body": "x"}, true},
		{"no directive", table("Notes", false), map[string]any{"body": "x"}, false},
		{"value given", table("Notes", true), map[string]any{"updated_at": "2026-01-01T00:00:00Z"}, false},
		{"comment edited", table("TicketComments", true), map[string]any{"body": "x"}, true},
		{"comment resolved", table("TicketComments", true), map[string]any{"resolution": "resolved"}, false},
	} {
		plain, _, err := BuildUpdate(tc.table, "1", tc.values, []string{"id"})
		if err != nil {
			t.Fatal(err)
		}
		checked, _, err := BuildUpdateChecked(tc.table, "1", tc.values, []string{"id"}, "body", "old")
		if err != nil {
			t.Fatal(err)
		}
		matching, _, err := BuildUpdateMatching(tc.table, "1", tc.values, []string{"id"}, map[string]any{"body": nil})
		if err != nil {
			t.Fatal(err)
		}
		for builder, sql := range map[string]string{"BuildUpdate": plain, "BuildUpdateChecked": checked, "BuildUpdateMatching": matching} {
			if got := strings.Contains(sql, bump); got != tc.want {
				t.Errorf("%s: %s bumps = %v, want %v: %s", tc.name, builder, got, tc.want, sql)
			}
		}
	}
}
