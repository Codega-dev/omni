package main

import (
	"context"
	"testing"
)

// TestPluginShouldRun pins the one verdict predicate: enabled and not
// rejected may start (pending registers dark so the admin sees the
// announcement); disabled or rejected must not.
func TestPluginShouldRun(t *testing.T) {
	cases := []struct {
		name string
		row  pluginRow
		want bool
	}{
		{"enabled approved runs", pluginRow{Name: "a", Enabled: true, Approved: "approved"}, true},
		{"pending enabled runs dark", pluginRow{Name: "b", Enabled: true, Approved: "pending"}, true},
		{"legacy blank verdict runs", pluginRow{Name: "c", Enabled: true}, true},
		{"disabled approved stops", pluginRow{Name: "d", Enabled: false, Approved: "approved"}, false},
		{"disabled pending stops", pluginRow{Name: "e", Enabled: false, Approved: "pending"}, false},
		{"rejected enabled stops", pluginRow{Name: "f", Enabled: true, Approved: "rejected"}, false},
		{"rejected disabled stops", pluginRow{Name: "g", Enabled: false, Approved: "rejected"}, false},
	}
	for _, tc := range cases {
		if got := pluginShouldRun(tc.row); got != tc.want {
			t.Errorf("%s: pluginShouldRun(%+v) = %v, want %v", tc.name, tc.row, got, tc.want)
		}
	}
}

// TestTrustOnInstall pins the one install-time trust statement: under
// the packaged policy it approves the named row and marks it
// Plugins.packaged when it is pending or approved-but-unmarked (a rejected
// row is untouched by the WHERE clause); under manual, or any unknown
// value, it issues no statement at all.
func TestTrustOnInstall(t *testing.T) {
	db := &execRecorder{}
	if err := trustOnInstall(context.Background(), db, "git", "packaged"); err != nil {
		t.Fatalf("trustOnInstall: %v", err)
	}
	if len(db.stmts) != 1 {
		t.Fatalf("wrote %d statements, want 1", len(db.stmts))
	}
	if db.stmts[0] != trustPromoteStmt {
		t.Errorf("trust statement = %q, want %q", db.stmts[0], trustPromoteStmt)
	}
	if args := db.args[0]; len(args) != 1 || args[0] != "git" {
		t.Errorf("trust args = %v, want [git]", args)
	}

	for _, trust := range []string{"manual", "", "whatever"} {
		db := &execRecorder{}
		if err := trustOnInstall(context.Background(), db, "git", trust); err != nil {
			t.Fatalf("trustOnInstall(%q): %v", trust, err)
		}
		if len(db.stmts) != 0 {
			t.Errorf("trust %q wrote %d statements, want 0 (approves nothing)", trust, len(db.stmts))
		}
	}
}
