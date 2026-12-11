// Package schema_test pins properties of the shipped schema that other repos
// and the deployment sequence depend on. The whole directory is the schema —
// see parser.MergeDir.
package schema_test

import (
	"testing"

	"example.com/omni/gen/ir"
	"example.com/omni/gen/parser"
)

func pluginsTable(t *testing.T) ir.TableDef {
	t.Helper()
	s, err := parser.ParseDir(".")
	if err != nil {
		t.Fatalf("schema does not parse: %v", err)
	}
	for _, tbl := range s.Tables {
		if tbl.Name == "Plugins" {
			return tbl
		}
	}
	t.Fatal("no Plugins table in the schema")
	return ir.TableDef{}
}

// A plugin that cannot do its job still registers and says why (see
// PLUGINS.md). The reason lands in these two columns, and the server's
// registration upsert names them literally — drop or rename one and every
// register_handlers frame starts failing its write, which the store only
// logs. Nothing else would fail loudly, so pin them here.
//
// Nullable on purpose, for the same reason the Bugs contract fields are:
// the columns were added to a table that already had rows, and an added
// NOT NULL column with no default is what makes /schema/apply demand
// allowDestructive.
func TestPlugins_StatusColumnsAreNullable(t *testing.T) {
	regs := pluginsTable(t)
	byName := map[string]*ir.FieldDef{}
	for i := range regs.Fields {
		byName[regs.Fields[i].Name] = &regs.Fields[i]
	}

	for _, name := range []string{"status", "status_message"} {
		f, ok := byName[name]
		if !ok {
			t.Errorf("Plugins has no %s column — an unconfigured plugin has nowhere to report", name)
			continue
		}
		if !f.Nullable {
			t.Errorf("Plugins.%s is NOT NULL with no default, so adding it "+
				"needs allowDestructive — the upgrade is meant to be additive", name)
		}
	}
}

// TestPlugins_EnabledSwitch: the plugins page binds its on/off
// switch to this column, and the store syncs it from the roster on every
// announcement. It must exist with a true default so pre-switch rows read
// enabled, and a default (not just nullability) so adding it to a table
// that already has rows never demands allowDestructive.
func TestPlugins_EnabledSwitch(t *testing.T) {
	regs := pluginsTable(t)
	byName := map[string]*ir.FieldDef{}
	for i := range regs.Fields {
		byName[regs.Fields[i].Name] = &regs.Fields[i]
	}
	f, ok := byName["enabled"]
	if !ok {
		t.Fatal("Plugins has no enabled column — the lifecycle switch has nothing to bind")
	}
	if f.Default != "true" {
		t.Errorf("Plugins.enabled default = %q, want true so existing rows read enabled", f.Default)
	}
}

// TestPlugins_ApprovalVerdict: the trust gate. New
// registrations land pending (never approved-by-default), the plugins
// page filters on the column (rejected hides by default), and the admin
// view sorts refusals by recency. approved must carry its pending
// default so the ADD COLUMN backfills existing rows into the gate
// instead of demanding allowDestructive; rejected_attempts defaults to
// zero for the same reason.
func TestPlugins_ApprovalVerdict(t *testing.T) {
	regs := pluginsTable(t)
	byName := map[string]*ir.FieldDef{}
	for i := range regs.Fields {
		byName[regs.Fields[i].Name] = &regs.Fields[i]
	}
	approved, ok := byName["approved"]
	if !ok {
		t.Fatal("Plugins has no approved column — the trust verdict has nowhere to live")
	}
	if approved.Default != "'pending'" {
		t.Errorf("Plugins.approved default = %q, want 'pending' so new registrations land unapproved", approved.Default)
	}
	if !approved.Filterable {
		t.Error("Plugins.approved is not filterable — the plugins page cannot hide rejected rows")
	}
	attempts, ok := byName["rejected_attempts"]
	if !ok {
		t.Fatal("Plugins has no rejected_attempts column — refused re-registrations leave no trace")
	}
	if attempts.Default != "0" {
		t.Errorf("Plugins.rejected_attempts default = %q, want 0", attempts.Default)
	}
	recency, ok := byName["last_rejected_at"]
	if !ok {
		t.Fatal("Plugins has no last_rejected_at column — the admin view cannot sort refusals")
	}
	if !recency.Nullable {
		t.Error("Plugins.last_rejected_at must be nullable — most plugins are never refused")
	}
}
