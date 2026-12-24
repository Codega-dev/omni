package main

import (
	"context"
	"log/slog"
	"strings"
	"testing"
)

const (
	arGroup     = "bbbbbbbb-0000-0000-0000-000000000001"
	arPrincipal = "bbbbbbbb-0000-0000-0000-000000000002"
	arRole      = "bbbbbbbb-0000-0000-0000-000000000003"
	arTicket    = "bbbbbbbb-0000-0000-0000-000000000004"
)

func arRoleDB() *recordingDB {
	return &recordingDB{
		requests: map[string]accessRequestRow{
			arTicket: {
				groupID: arGroup, state: "requested", principalID: arPrincipal,
				roleID: arRole, origin: "human",
			},
		},
		roleGroups:   map[string]roleGroupRow{arRole: {groupID: arGroup, name: "Editor"}},
		memberCounts: map[string]int{arRole: 12},
	}
}

func arGrantsDB() *recordingDB {
	return &recordingDB{
		requests: map[string]accessRequestRow{
			arTicket: {
				groupID: arGroup, state: "requested", principalID: arPrincipal,
				grants: `[{"resource":"invoices","action":"write"}]`, origin: "human",
			},
		},
		roleGroups:   map[string]roleGroupRow{arRole: {groupID: arGroup, name: "Editor"}},
		memberCounts: map[string]int{arRole: 12},
	}
}

func hasKind(db *recordingDB, kinds ...string) map[string]bool {
	set := map[string]bool{}
	for _, k := range db.kinds() {
		set[k] = true
	}
	out := map[string]bool{}
	for _, w := range kinds {
		out[w] = set[w]
	}
	return out
}

// TestApprove_Membership pins the role request: approval writes exactly
// the one Memberships row (principal, group, role), bumps the version,
// moves the ticket, and writes nothing else.
func TestApprove_Membership(t *testing.T) {
	db := arRoleDB()
	s := newPluginStore(db, slog.Default())

	res, err := s.approveAccessRequest(context.Background(), arTicket, "membership", "")
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if res["approved"] != true || res["role"] != "Editor" {
		t.Errorf("result = %v", res)
	}
	got := hasKind(db, "ensure-membership", "bump-version", "ticket-state-move", "comment-insert", "grant", "ensure-role")
	for _, w := range []string{"ensure-membership", "bump-version", "ticket-state-move", "comment-insert"} {
		if !got[w] {
			t.Errorf("trace = %v, want %q", db.kinds(), w)
		}
	}
	if got["grant"] || got["ensure-role"] {
		t.Errorf("membership approval wrote grants or roles: %v", db.kinds())
	}
	// The membership is exactly (principal, group, role).
	found := false
	for i, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO memberships") {
			a := db.args[i]
			if a[0].(string) == arPrincipal && a[1].(string) == arGroup && a[2].(string) == arRole {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("no exact (principal, group, role) membership in %v", db.kinds())
	}
}

// TestApprove_Membership_RoleInOtherGroup pins the role-group
// invariant on approval: a request whose role is defined in another
// group than the request's group is refused and writes nothing.
func TestApprove_Membership_RoleInOtherGroup(t *testing.T) {
	db := arRoleDB()
	// The role now lives in another group than the request's group.
	db.roleGroups[arRole] = roleGroupRow{groupID: "bbbbbbbb-0000-0000-0000-000000000099", name: "Editor"}
	s := newPluginStore(db, slog.Default())

	if _, err := s.approveAccessRequest(context.Background(), arTicket, "membership", ""); err == nil {
		t.Fatal("approving a membership whose role is defined in another group was accepted")
	}
	for _, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO memberships") {
			t.Errorf("refused approval wrote a membership: %v", db.kinds())
		}
	}
}

// TestApprove_NewRole pins the exception: a grants request approved as
// new_role leaves a GroupRoles row with origin = the ticket, the rules,
// and one membership.
func TestApprove_NewRole(t *testing.T) {
	db := arGrantsDB()
	s := newPluginStore(db, slog.Default())

	res, err := s.approveAccessRequest(context.Background(), arTicket, "new_role", "")
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	role, _ := res["role"].(string)
	if !strings.HasPrefix(role, "request:") {
		t.Errorf("role = %q, want request:<short id>", role)
	}
	var origin string
	for i, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO grouproles") {
			origin = db.args[i][2].(string)
		}
	}
	if origin != arTicket {
		t.Errorf("exception role origin = %q, want the ticket", origin)
	}
	got := hasKind(db, "grant", "ensure-membership", "bump-version", "ticket-state-move")
	for w := range got {
		if !got[w] {
			t.Errorf("trace = %v, want %q", db.kinds(), w)
		}
	}
}

// TestApprove_ExtendRoleReportsMembers pins the member count: the result
// and the ticket comment both carry how many users hold the role.
func TestApprove_ExtendRoleReportsMembers(t *testing.T) {
	db := arGrantsDB()
	s := newPluginStore(db, slog.Default())

	res, err := s.approveAccessRequest(context.Background(), arTicket, "extend_role", arRole)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if res["members"] != 12 {
		t.Errorf("members = %v, want 12", res["members"])
	}
	found := false
	for i, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO ticketcomments") {
			if strings.Contains(db.args[i][2].(string), "12 user(s)") {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("approval comment carries no member count: %v", db.kinds())
	}
}

// TestApprove_InvalidModeShape pins the invalid pairs: a role request
// cannot extend or mint, a grants request cannot mint a membership, and
// a plugin request cannot be approved as a new role or a membership.
func TestApprove_InvalidModeShape(t *testing.T) {
	plugTicket := "bbbbbbbb-0000-0000-0000-000000000005"
	plugUser := "bbbbbbbb-0000-0000-0000-000000000006"
	db := &recordingDB{
		requests: map[string]accessRequestRow{
			arTicket: {
				groupID: arGroup, state: "requested", principalID: arPrincipal,
				roleID: arRole, origin: "human",
			},
			plugTicket: {
				groupID: "sys-group", state: "requested", principalID: plugUser,
				grants: `[{"resource":"tickets","action":"read"}]`, origin: "plugin",
			},
		},
		roleGroups: map[string]roleGroupRow{arRole: {groupID: arGroup, name: "Editor"}},
	}
	s := newPluginStore(db, slog.Default())

	for _, tc := range []struct{ id, mode, role string }{
		{arTicket, "extend_role", arRole},
		{arTicket, "new_role", ""},
		{plugTicket, "membership", ""},
		{plugTicket, "new_role", ""},
		{arTicket, "bogus", ""},
	} {
		if _, err := s.approveAccessRequest(context.Background(), tc.id, tc.mode, tc.role); err == nil {
			t.Errorf("approved invalid pair %v", tc)
		}
	}
	if _, err := s.approveAccessRequest(context.Background(), "nope", "membership", ""); err == nil {
		t.Error("unknown ticket approved")
	}
}

// TestApprove_PluginRequestCallsGrantDeclared pins the plugin path: a
// plugin request approved as extend_role onto its plugin:<name> role
// calls grantDeclared, which clears needs-permissions.
func TestApprove_PluginRequestCallsGrantDeclared(t *testing.T) {
	plugTicket := "bbbbbbbb-0000-0000-0000-000000000005"
	plugUser := "bbbbbbbb-0000-0000-0000-000000000006"
	db := &recordingDB{
		requests: map[string]accessRequestRow{
			plugTicket: {
				groupID: "sys-group", state: "requested", principalID: plugUser,
				grants: `[{"resource":"tickets","action":"read"}]`, origin: "plugin",
			},
		},
		pluginByIdentity: map[string]pluginIdentityRow{plugUser: {id: "row-git", name: "git"}},
		permRows: map[string]permRow{
			"row-git": {
				name: "git", identity: plugUser,
				declared: `[{"resource":"tickets","action":"read"}]`,
				status:   "needs-permissions",
			},
		},
	}
	s := newPluginStore(db, slog.Default())

	res, err := s.approveAccessRequest(context.Background(), plugTicket, "extend_role", "role-plugin:git")
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if res["plugin"] != "git" {
		t.Errorf("result = %v", res)
	}
	got := hasKind(db, "status-flip", "ticket-state-move", "comment-insert")
	for w := range got {
		if !got[w] {
			t.Errorf("trace = %v, want %q", db.kinds(), w)
		}
	}
}

// TestDeny_WritesNothing pins denial: the ticket moves to denied and the
// denial is commented, but no membership, grant, or role is written.
func TestDeny_WritesNothing(t *testing.T) {
	db := arGrantsDB()
	s := newPluginStore(db, slog.Default())

	if err := s.denyAccessRequest(context.Background(), arTicket, "not now"); err != nil {
		t.Fatalf("deny: %v", err)
	}
	got := hasKind(db, "ticket-state-move", "comment-insert", "ensure-membership", "grant", "ensure-role", "bump-version")
	if !got["ticket-state-move"] || !got["comment-insert"] {
		t.Errorf("trace = %v, want move + comment", db.kinds())
	}
	for _, w := range []string{"ensure-membership", "grant", "ensure-role", "bump-version"} {
		if got[w] {
			t.Errorf("denial wrote %q: %v", w, db.kinds())
		}
	}
}

// TestWriteScope_AccessRequestsAnchored pins the write-scope anchor: an
// accessrequests write authorizes at the row's group, like Memberships.
func TestWriteScope_AccessRequestsAnchored(t *testing.T) {
	db := &recordingDB{groups: map[string]bool{arGroup: true}}
	scope := writeScope{db: db}
	paths, err := scope.TargetPaths(context.Background(), "accessrequests", nil, map[string]any{"group_id": arGroup})
	if err != nil {
		t.Fatalf("TargetPaths: %v", err)
	}
	if len(paths) != 1 || paths[0] != arGroup {
		t.Errorf("paths = %v, want the row's group", paths)
	}
}

// TestWriteScope_GroupRolesServerColumnsRejected pins the server-only
// rule: a client write that sets template or origin is refused, while an
// ordinary role write passes.
func TestWriteScope_GroupRolesServerColumnsRejected(t *testing.T) {
	db := &recordingDB{groups: map[string]bool{arGroup: true}}
	scope := writeScope{db: db}
	ctx := context.Background()
	for _, col := range []string{"template", "origin"} {
		if _, err := scope.TargetPaths(ctx, "grouproles", nil,
			map[string]any{"name": "editor", "group_id": arGroup, col: "forged"}); err == nil {
			t.Errorf("client write setting %s was accepted", col)
		}
	}
	paths, err := scope.TargetPaths(ctx, "grouproles", nil,
		map[string]any{"name": "editor", "group_id": arGroup})
	if err != nil {
		t.Fatalf("ordinary role write refused: %v", err)
	}
	if len(paths) != 1 || paths[0] != arGroup {
		t.Errorf("paths = %v, want the row's group", paths)
	}
}
