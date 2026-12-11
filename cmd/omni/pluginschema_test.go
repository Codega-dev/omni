package main

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"example.com/omni/internal/engine"
	"example.com/omni/internal/pluginproto"
)

const proposal = "ticket Requirements {\n  component text\n}\n"

// TestRegistered_UnapprovedSchemaIsNeedsSchema: a plugin cannot know whether
// an operator approved its vocabulary, so the server decides. Until the
// fragment recorded under its name matches what it proposes, the plugin is
// reported needs-schema — whatever it claimed about itself.
func TestRegistered_UnapprovedSchemaIsNeedsSchema(t *testing.T) {
	db := &recordingDB{} // no fragments recorded at all
	s := newPluginStore(db, quiet())

	s.Registered(engine.PluginRegistration{
		PluginID: "c1", Name: "mci", Status: engine.StatusReady, Schema: proposal,
	})

	status, stored := upsertStatusAndSchema(t, db)
	if status != engine.StatusNeedsSchema {
		t.Errorf("status = %q, want %q — the plugin claimed ready but its tables do not exist",
			status, engine.StatusNeedsSchema)
	}
	if stored != proposal {
		t.Errorf("proposal not recorded for the operator to approve: %q", stored)
	}
}

// TestRegistered_ApprovedSchemaKeepsReportedStatus: once the applied fragment
// matches, the server stops overriding and the plugin's own status stands.
func TestRegistered_ApprovedSchemaKeepsReportedStatus(t *testing.T) {
	db := &recordingDB{fragments: map[string]string{"mci": proposal}}
	s := newPluginStore(db, quiet())

	s.Registered(engine.PluginRegistration{
		PluginID: "c1", Name: "mci", Status: engine.StatusReady, Schema: proposal,
	})

	if status, _ := upsertStatusAndSchema(t, db); status != engine.StatusReady {
		t.Errorf("status = %q, want ready once the fragment is applied", status)
	}
}

// TestRegistered_StaleSchemaIsNeedsSchema: a plugin upgraded to want more
// columns is as unapproved as one that was never approved.
func TestRegistered_StaleSchemaIsNeedsSchema(t *testing.T) {
	db := &recordingDB{fragments: map[string]string{"mci": proposal}}
	s := newPluginStore(db, quiet())

	s.Registered(engine.PluginRegistration{
		PluginID: "c1", Name: "mci", Status: engine.StatusReady,
		Schema: proposal + "\nticket Tests {\n  test_ref text\n}\n",
	})

	if status, _ := upsertStatusAndSchema(t, db); status != engine.StatusNeedsSchema {
		t.Errorf("status = %q, want needs-schema for a fragment that grew", status)
	}
}

// TestRegistered_NoSchemaIsUntouched: the great majority of plugins own no
// tables, and must not be dragged through a schema check they never asked for.
func TestRegistered_NoSchemaIsUntouched(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, quiet())

	s.Registered(engine.PluginRegistration{
		PluginID: "c1", Name: "git", Status: engine.StatusReady,
	})

	for _, k := range db.kinds() {
		if k == "fragment-lookup" {
			t.Error("a plugin declaring no schema still triggered a fragment lookup")
		}
	}
	if status, stored := upsertStatusAndSchema(t, db); status != engine.StatusReady || stored != "" {
		t.Errorf("status = %q, proposal = %q; want ready with nothing recorded", status, stored)
	}
}

// upsertStatusAndSchema pulls the status and proposed_schema arguments out of
// the registration upsert.
func upsertStatusAndSchema(t *testing.T, db *recordingDB) (status, schema string) {
	t.Helper()
	for i, stmt := range db.stmts {
		if !strings.Contains(stmt, "INSERT INTO plugins") {
			continue
		}
		status, _ = db.args[i][5].(string)
		schema, _ = db.args[i][7].(string)
		return status, schema
	}
	t.Fatal("no registration upsert was issued")
	return "", ""
}

// upsertStatusAndDeclared pulls the status and declared_permissions arguments
// out of the registration upsert.
func upsertStatusAndDeclared(t *testing.T, db *recordingDB) (status string, declared string) {
	t.Helper()
	for i, stmt := range db.stmts {
		if !strings.Contains(stmt, "INSERT INTO plugins") {
			continue
		}
		status, _ = db.args[i][5].(string)
		switch v := db.args[i][12].(type) {
		case []byte:
			declared = string(v)
		case string:
			declared = v
		}
		return status, declared
	}
	t.Fatal("no registration upsert was issued")
	return "", ""
}

// TestRegistered_UnapprovedPermissionsIsNeedsPermissions: a plugin whose
// manifest is not yet granted reports needs-permissions, whatever it claimed.
func TestRegistered_UnapprovedPermissionsIsNeedsPermissions(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, quiet())

	s.Registered(engine.PluginRegistration{
		PluginID: "c1", Name: "git", Status: engine.StatusReady,
		Permissions: []pluginproto.Grant{{Resource: "tickets", Action: "read"}},
	})

	status, stored := upsertStatusAndDeclared(t, db)
	if status != engine.StatusNeedsPermissions {
		t.Errorf("status = %q, want %q — the plugin claimed ready but its manifest is ungranted",
			status, engine.StatusNeedsPermissions)
	}
	if !strings.Contains(stored, `"tickets"`) {
		t.Errorf("declared manifest not recorded for the operator to approve: %q", stored)
	}
}

// TestRegistered_ApprovedPermissionsKeepsReportedStatus: once the manifest is
// a subset of what plugin:<name> holds, the plugin's own status stands.
func TestRegistered_ApprovedPermissionsKeepsReportedStatus(t *testing.T) {
	db := &recordingDB{granted: map[string]bool{"tickets\x00read": true}}
	s := newPluginStore(db, quiet())

	s.Registered(engine.PluginRegistration{
		PluginID: "c1", Name: "git", Status: engine.StatusReady,
		Permissions: []pluginproto.Grant{{Resource: "tickets", Action: "read"}},
	})

	if status, _ := upsertStatusAndDeclared(t, db); status != engine.StatusReady {
		t.Errorf("status = %q, want ready once the manifest is granted", status)
	}
}

// TestRegistered_NoPermissionsIsUntouched: a plugin declaring nothing is not
// dragged through a permission check it never asked for.
func TestRegistered_NoPermissionsIsUntouched(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, quiet())

	s.Registered(engine.PluginRegistration{
		PluginID: "c1", Name: "git", Status: engine.StatusReady,
	})

	for _, k := range db.kinds() {
		if k == "perm-check" {
			t.Error("a plugin declaring no permissions still triggered a permission lookup")
		}
	}
	if status, stored := upsertStatusAndDeclared(t, db); status != engine.StatusReady || stored != "" {
		t.Errorf("status = %q, declared = %q; want ready with nothing recorded", status, stored)
	}
}

// TestFragmentApproval_GrantsDeclaredTables pins the schema-approval half of
// one-decision ownership: applying a plugin fragment grants plugin:<name>
// the four table actions on every table it declares, and system_admin the
// same, as bootstrap does for every core table.
func TestFragmentApproval_GrantsDeclaredTables(t *testing.T) {
	db := &recordingDB{}
	dsl := "table Invoices {\n  id uuid pk\n}\n\nticket Expenses {\n  amount int\n}\n"
	grantFragmentTables(context.Background(), db, quiet(), "acme", dsl)

	grants := 0
	for i, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO rolepermissions") {
			grants++
			_ = i
		}
	}
	// 2 roles (plugin:acme, system_admin) x 2 tables x 4 actions, plus
	// 2 roles x 1 ticket kind x 3 ticket actions.
	if grants != 22 {
		t.Errorf("fragment grants = %d rolepermission inserts, want 22 (2 roles x 2 tables x 4 actions + 2 roles x 1 ticket x 3 ticket actions): %v", grants, db.kinds())
	}
	// The ticket actions land on the ticket block only, for both roles:
	// without them nobody — not even the operator — could move a
	// plugin-owned ticket kind.
	held := map[string]bool{} // role/resource/action
	for i, st := range db.stmts {
		if !strings.Contains(st, "INSERT INTO rolepermissions") || len(db.args[i]) < 3 {
			continue
		}
		role, _ := db.args[i][0].(string)
		res, _ := db.args[i][1].(string)
		action, _ := db.args[i][2].(string)
		held[role+"/"+res+"/"+action] = true
	}
	for _, role := range []string{"role-plugin:acme", "role-system_admin"} {
		for _, action := range []string{"transition", "assign", "change_owner"} {
			if !held[role+"/expenses/"+action] {
				t.Errorf("%s lacks %s on the ticket kind expenses: %v", role, action, held)
			}
			if held[role+"/invoices/"+action] {
				t.Errorf("%s granted %s on the plain table invoices", role, action)
			}
		}
	}
	adminLookup := false
	for _, args := range db.args {
		for _, a := range args {
			if a == "system_admin" {
				adminLookup = true
			}
		}
	}
	if !adminLookup {
		t.Error("system_admin was never looked up: a fresh install's operator cannot read the plugin's tables")
	}
	// The grant resources name the declared tables.
	found := map[string]bool{}
	for i, st := range db.stmts {
		if !strings.Contains(st, "INSERT INTO rolepermissions") {
			continue
		}
		if len(db.args[i]) >= 2 {
			if res, ok := db.args[i][1].(string); ok {
				found[res] = true
			}
		}
	}
	for _, want := range []string{"invoices", "expenses"} {
		if !found[want] {
			t.Errorf("no grant on %q: %v", want, found)
		}
	}
	// Revocation runs exactly once.
	revokes := 0
	for _, st := range db.stmts {
		if strings.Contains(st, "DELETE FROM rolepermissions") {
			revokes++
		}
	}
	if revokes != 1 {
		t.Errorf("revokes = %d, want 1: %v", revokes, db.stmts)
	}
}

// TestFragmentTables_ListsDeclaredTables pins the DSL surface: every block
// kind that creates a table counts, lower-cased and deduplicated.
func TestFragmentTables_ListsDeclaredTables(t *testing.T) {
	got := fragmentTables("table Invoices {\n id uuid pk\n}\n\nticket Bugs {\n severity text\n}\n")
	if len(got) != 2 || got[0] != "bugs" || got[1] != "invoices" {
		t.Errorf("fragmentTables = %v, want [bugs invoices]", got)
	}
	if got := fragmentTickets("table Invoices {\n id uuid pk\n}\n\nticket Bugs {\n severity text\n}\n"); len(got) != 1 || got[0] != "bugs" {
		t.Errorf("fragmentTickets = %v, want [bugs]", got)
	}
}

// TestFragmentRevocation_CoversTicketActions: the plugin role's ticket
// actions on a resource the fragment no longer declares go the same way
// its table actions do.
func TestFragmentRevocation_CoversTicketActions(t *testing.T) {
	db := &recordingDB{}
	grantFragmentTables(context.Background(), db, quiet(), "acme", "table Invoices {\n  id uuid pk\n}\n")
	for _, st := range db.stmts {
		if strings.Contains(st, "DELETE FROM rolepermissions") {
			for _, a := range []string{"'transition'", "'assign'", "'change_owner'"} {
				if !strings.Contains(st, a) {
					t.Errorf("revocation misses %s: %s", a, st)
				}
			}
			return
		}
	}
	t.Error("no revocation statement issued")
}

// TestGrantGroupFragmentTables_TicketActionsOnTicketKinds: a group
// fragment's ticket kind gives the applying role the ticket actions; its
// plain tables do not.
func TestGrantGroupFragmentTables_TicketActionsOnTicketKinds(t *testing.T) {
	db := &recordingDB{}
	grantGroupFragmentTables(context.Background(), db, nil, "role-acme", "", "table Orders {\n  id uuid pk\n}\n\nticket Claims {\n  amount int\n}\n")
	granted := map[string]bool{}
	for i, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO rolepermissions") {
			granted[db.args[i][1].(string)+"/"+db.args[i][2].(string)] = true
		}
	}
	for _, a := range []string{"transition", "assign", "change_owner"} {
		if !granted["claims/"+a] {
			t.Errorf("no %s on the ticket kind claims: %v", a, granted)
		}
		if granted["orders/"+a] {
			t.Errorf("%s granted on the plain table orders", a)
		}
	}
}

// TestFragmentChannels_ListsDeclaredChannels: a fragment's channel blocks
// become channel:<pattern> resources — the pattern is the resource — and
// table blocks are not channels.
func TestFragmentChannels_ListsDeclaredChannels(t *testing.T) {
	got := fragmentChannels("channel Chat.* \"rooms\" {\n  access granted\n}\ntable Invoices {\n id uuid pk\n}\nchannel git.changed {\n}\n")
	if len(got) != 2 || got[0] != "channel:chat.*" || got[1] != "channel:git.changed" {
		t.Errorf("fragmentChannels = %v, want [channel:chat.* channel:git.changed]", got)
	}
	if tables := fragmentTables("channel chat.* {\n}\n"); len(tables) != 0 {
		t.Errorf("fragmentTables counted a channel as a table: %v", tables)
	}
}

// TestRegistered_EnsuresPrincipalAndOperatorInvoke pins one-role-per-plugin:
// the registration ensures the plugin:<name> role, binds the membership,
// bumps the version, and grants system_admin invoke on each handler.
func TestRegistered_EnsuresPrincipalAndOperatorInvoke(t *testing.T) {
	db := &recordingDB{granted: map[string]bool{"tickets\x00read": true}}
	s := newPluginStore(db, quiet())

	s.Registered(engine.PluginRegistration{
		PluginID: "c1", Name: "git", Identity: "user-git", Status: engine.StatusReady,
		Handlers:    []string{"Git.Read"},
		Permissions: []pluginproto.Grant{{Resource: "tickets", Action: "read"}},
	})

	kinds := db.kinds()
	for _, want := range []string{"ensure-role", "ensure-membership", "bump-version", "grant"} {
		found := false
		for _, k := range kinds {
			if k == want {
				found = true
			}
		}
		if !found {
			t.Errorf("trace %v missing %q", kinds, want)
		}
	}
	// The invoke grant names the lower-cased handler resource.
	found := false
	for i := range db.stmts {
		if db.kinds()[i] != "grant" {
			continue
		}
		if len(db.args[i]) >= 2 && db.args[i][1] == "handler:git.read" {
			found = true
		}
	}
	if !found {
		t.Errorf("no invoke grant on handler:git.read in %v", db.args)
	}
}

// TestFragmentApplied_MatchingFragmentLeavesNeedsSchema: a needs-schema row
// whose proposal equals the recorded fragment moves to ready with one
// plugins.updated publish — the apply heals the row, no re-registration.
func TestFragmentApplied_MatchingFragmentLeavesNeedsSchema(t *testing.T) {
	db := &recordingDB{
		fragments: map[string]string{"mci": proposal},
		pluginByName: map[string]permRow{
			"mci": {name: "mci", identity: "user-mci", status: engine.StatusNeedsSchema, proposed: proposal},
		},
	}
	s := newPluginStore(db, quiet())

	s.FragmentApplied(context.Background(), "mci")

	updates := 0
	for i, stmt := range db.stmts {
		if strings.Contains(stmt, "UPDATE plugins SET status =") {
			updates++
			if got := db.args[i][1].(string); got != engine.StatusReady {
				t.Errorf("status update = %q, want ready", got)
			}
		}
	}
	if updates != 1 {
		t.Errorf("status updates = %d, want 1: %v", updates, db.kinds())
	}
	publishes := 0
	for _, k := range db.kinds() {
		if k == "event:updated" {
			publishes++
		}
	}
	if publishes != 1 {
		t.Errorf("plugins.updated publishes = %d, want 1: %v", publishes, db.kinds())
	}
}

// TestFragmentApplied_MissingGrantsIsNeedsPermissions: the fragment matches
// but a declared grant is still missing, so the row moves to
// needs-permissions, publishes, and links the already-filed access request
// on status_message.
func TestFragmentApplied_MissingGrantsIsNeedsPermissions(t *testing.T) {
	db := &recordingDB{
		fragments: map[string]string{"mci": proposal},
		pluginByName: map[string]permRow{
			"mci": {
				name:     "mci",
				identity: "user-mci",
				status:   engine.StatusNeedsSchema,
				proposed: proposal,
				declared: `[{"resource":"tickets","action":"read"}]`,
			},
		},
	}
	s := newPluginStore(db, quiet())

	s.FragmentApplied(context.Background(), "mci")

	updates := 0
	for i, stmt := range db.stmts {
		if strings.Contains(stmt, "UPDATE plugins SET status =") {
			updates++
			if got := db.args[i][1].(string); got != engine.StatusNeedsPermissions {
				t.Errorf("status update = %q, want needs-permissions", got)
			}
		}
	}
	if updates != 1 {
		t.Errorf("status updates = %d, want 1: %v", updates, db.kinds())
	}
	held := map[string]bool{}
	for _, k := range db.kinds() {
		held[k] = true
	}
	if !held["event:updated"] {
		t.Errorf("no plugins.updated publish: %v", db.kinds())
	}
	if !held["status-message"] {
		t.Errorf("no access-request link write: %v", db.kinds())
	}
}

// TestFragmentApplied_StaleFragmentStaysNeedsSchema: the applied text differs
// from the proposal, so the row stays needs-schema with no update and no
// event.
func TestFragmentApplied_StaleFragmentStaysNeedsSchema(t *testing.T) {
	db := &recordingDB{
		fragments: map[string]string{"mci": proposal},
		pluginByName: map[string]permRow{
			"mci": {
				name:     "mci",
				identity: "user-mci",
				status:   engine.StatusNeedsSchema,
				proposed: proposal + "\nticket Tests {\n  test_ref text\n}\n",
			},
		},
	}
	s := newPluginStore(db, quiet())

	s.FragmentApplied(context.Background(), "mci")

	for _, k := range db.kinds() {
		if k == "status-flip" {
			t.Errorf("stale fragment flipped the status: %v", db.kinds())
		}
		if k == "event:updated" {
			t.Errorf("stale fragment published an update: %v", db.kinds())
		}
	}
}

// TestFragmentApplied_OnlyNeedsSchemaRowsMove: rows at any other status —
// and an unknown name — are left alone, with no update and no event.
func TestFragmentApplied_OnlyNeedsSchemaRowsMove(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status string
		stub   bool
	}{
		{"ready row", engine.StatusReady, true},
		{"degraded row", "degraded", true},
		{"needs-permissions row", engine.StatusNeedsPermissions, true},
		{"unknown name", engine.StatusNeedsSchema, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &recordingDB{fragments: map[string]string{"mci": proposal}}
			if tc.stub {
				db.pluginByName = map[string]permRow{
					"mci": {name: "mci", identity: "user-mci", status: tc.status, proposed: proposal},
				}
			}
			s := newPluginStore(db, quiet())

			s.FragmentApplied(context.Background(), "mci")

			for _, k := range db.kinds() {
				if k == "status-flip" || k == "event:updated" {
					t.Errorf("kind %q issued for %s: %v", k, tc.name, db.kinds())
					break
				}
			}
		})
	}
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
