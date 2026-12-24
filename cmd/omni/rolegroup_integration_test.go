//go:build integration

package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/graphql-go/graphql"

	"example.com/omni/internal/auth"
)

// The role-group invariant holds on every write path: the boot-installed
// BEFORE trigger refuses a membership, sign-up rule or group mapping
// naming a role defined in another group, refuses moving a held role,
// and the boot check counts pre-existing violations without touching
// them. The authz fixture's seed itself holds one cross-group
// membership (azTeamMembership), which is exactly the pre-existing-row
// case the check must report.
func TestRoleGroupInvariant_Integration(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()

	// The fixture is seeded without the trigger; install it now, like
	// boot, then count the pre-existing violation.
	if err := ensureRoleGroupTrigger(ctx, pool); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	violations, err := countRoleGroupViolations(ctx, pool)
	if err != nil {
		t.Fatalf("count violations: %v", err)
	}
	byTable := map[string]int{}
	for _, v := range violations {
		byTable[v.table] = v.count
	}
	if byTable["memberships"] != 1 {
		t.Errorf("pre-existing memberships violations = %d, want 1", byTable["memberships"])
	}
	if byTable["signuprules"] != 0 || byTable["groupmappings"] != 0 {
		t.Errorf("pre-existing violations = %v, want only the one membership", byTable)
	}

	// The boot check logs the count and leaves the row alone.
	var buf strings.Builder
	log := slog.New(slog.NewTextHandler(&buf, nil))
	if err := checkRoleGroupInvariant(ctx, pool, log); err != nil {
		t.Fatalf("check: %v", err)
	}
	if !strings.Contains(buf.String(), "memberships") || !strings.Contains(buf.String(), "count=1") {
		t.Errorf("boot check did not log the membership count: %q", buf.String())
	}
	var stillThere bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM memberships WHERE id = $1::uuid)`, azTeamMembership).Scan(&stillThere); err != nil || !stillThere {
		t.Errorf("boot check changed the violating row: %v %v", stillThere, err)
	}

	// New writes naming a role from another group are refused, with the
	// role's name and both groups in the error.
	for _, gid := range []string{azTeam, azOther, azRoot} {
		_, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1, $2::uuid, $3::uuid)`, azAlice, gid, azAcmeRole)
		if err == nil || !strings.Contains(err.Error(), `"manager" is defined in group system.acme, not in`) {
			t.Errorf("membership in %s with acme's role: %v", gid, err)
		}
	}
	// A role from the row's own group is accepted.
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1, $2::uuid, $3::uuid)`, azAlice, azAcme, azAcmeRole); err != nil {
		t.Errorf("membership with own-group role: %v", err)
	}
	// A sign-up rule naming a role from another group is refused; a
	// rule with no role is accepted.
	if _, err := pool.Exec(ctx, `INSERT INTO signuprules(group_id, domain, effect, role_id) VALUES ($1::uuid, 'x.example.com', 'allow', $2::uuid)`, azTeam, azAcmeRole); err == nil || !strings.Contains(err.Error(), `"manager" is defined in group`) {
		t.Errorf("signup rule with foreign role: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO signuprules(group_id, domain, effect) VALUES ($1::uuid, 'y.example.com', 'allow')`, azTeam); err != nil {
		t.Errorf("signup rule with no role: %v", err)
	}
	// A group mapping naming a role from another group is refused.
	if _, err := pool.Exec(ctx, `INSERT INTO groupmappings(connection, external_id, group_id, group_role_id) VALUES ('scim:okta', 'ext-1', $1::uuid, $2::uuid)`, azTeam, azAcmeRole); err == nil || !strings.Contains(err.Error(), `"manager" is defined in group`) {
		t.Errorf("group mapping with foreign role: %v", err)
	}
	// Moving a held role is refused with the count; a role nothing
	// names moves.
	if _, err := pool.Exec(ctx, `UPDATE grouproles SET group_id = $1::uuid WHERE id = $2::uuid`, azOther, azAcmeRole); err == nil || !strings.Contains(err.Error(), "row(s) hold it") {
		t.Errorf("moving held role: %v", err)
	}
	// azGlobexRole is held by azGlobexAdmin, so moving it is refused
	// too; an unheld role moves.
	if _, err := pool.Exec(ctx, `UPDATE grouproles SET group_id = $1::uuid WHERE id = $2::uuid`, azOther, azGlobexRole); err == nil || !strings.Contains(err.Error(), "row(s) hold it") {
		t.Errorf("moving held globex role: %v", err)
	}
	var unheld string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid, 'unheld') RETURNING id::text`, azAcme).Scan(&unheld); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE grouproles SET group_id = $1::uuid WHERE id = $2::uuid`, azOther, unheld); err != nil {
		t.Errorf("moving unheld role: %v", err)
	}
}

// TestRoleGroupGraphQL_Integration pins the GraphQL face of the
// invariant: a membership or sign-up rule naming a role from the
// row's own group succeeds; one naming a role from the parent, a
// sibling or the root group is refused with the plain-sentence error.
func TestRoleGroupGraphQL_Integration(t *testing.T) {
	pool, irSchema := personalPoolAndIR(t)
	ctx := context.Background()
	if err := ensureRoleGroupTrigger(ctx, pool); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	eng := personalEngine(t, pool, irSchema)

	must := func(query string) string {
		var id string
		if err := pool.QueryRow(ctx, query).Scan(&id); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return id
	}
	acmeID := must(`INSERT INTO groups(name, kind, path) VALUES ('acme','user','system.acme') RETURNING id::text`)
	salesID := must(`INSERT INTO groups(name, kind, path) VALUES ('sales','user','system.acme.sales') RETURNING id::text`)
	supportID := must(`INSERT INTO groups(name, kind, path) VALUES ('support','user','system.acme.support') RETURNING id::text`)
	adminID := must(`INSERT INTO users(email, kind) VALUES ('admin@example.com','human') RETURNING id::text`)
	personID := must(`INSERT INTO users(email, kind) VALUES ('person@example.com','human') RETURNING id::text`)
	adminRoleID := must(`SELECT id::text FROM grouproles WHERE group_id=(SELECT id FROM groups WHERE path='system'::ltree) AND name='system_admin'`)
	editorID := must(fmt.Sprintf(`INSERT INTO grouproles(group_id, name) VALUES ('%s','editor') RETURNING id::text`, acmeID))
	_ = must(fmt.Sprintf(`INSERT INTO grouproles(group_id, name) VALUES ('%s','sales-role') RETURNING id::text`, salesID))
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid, (SELECT id FROM groups WHERE path='system'::ltree), $2::uuid)`, adminID, adminRoleID); err != nil {
		t.Fatal(err)
	}
	adminCtx := auth.WithUser(ctx, auth.User{ID: adminID, Kind: "human"})

	do := func(q string) string {
		res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: q})
		if len(res.Errors) > 0 {
			return res.Errors[0].Message
		}
		return ""
	}
	membership := func(group, role string) string {
		return fmt.Sprintf(`mutation { createMemberships(input: {userId: "%s", groupId: "%s", groupRoleId: "%s"}) { id } }`, personID, group, role)
	}
	if err := do(membership(acmeID, editorID)); err != "" {
		t.Errorf("membership with own-group role refused: %s", err)
	}
	// editor is defined in acme: refused in sales (child), support
	// (sibling) and system (parent/root).
	for _, tc := range []struct{ why, group string }{
		{"child group", salesID}, {"sibling group", supportID}, {"root group", ""},
	} {
		g := tc.group
		if g == "" {
			g = must(`SELECT id::text FROM groups WHERE path='system'::ltree`)
		}
		if err := do(membership(g, editorID)); !strings.Contains(err, `"editor" is defined in group system.acme, not in`) {
			t.Errorf("membership in %s with acme's editor: %s", tc.why, err)
		}
	}
	// Sign-up rules: same refusal for a role from another group; a
	// rule with no role is accepted.
	if err := do(fmt.Sprintf(`mutation { createSignupRules(input: {groupId: "%s", domain: "sales.example.com", effect: "allow", roleId: "%s"}) { id } }`, salesID, editorID)); !strings.Contains(err, `"editor" is defined in group`) {
		t.Errorf("signup rule with parent-group role: %s", err)
	}
	if err := do(fmt.Sprintf(`mutation { createSignupRules(input: {groupId: "%s", domain: "norole.example.com", effect: "allow"}) { id } }`, salesID)); err != "" {
		t.Errorf("signup rule with no role refused: %s", err)
	}
}
