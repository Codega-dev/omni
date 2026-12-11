//go:build integration

// Ticket-action grandfathering against a live Postgres (the scratch
// omni_authz_test database authzTestPool creates from
// CODEGEN_TEST_DATABASE_URL).
//
//	go test -tags integration ./cmd/omni/ -run GrandfatherTicketActions -v
package main

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func ticketRuleCount(t *testing.T, pool *pgxpool.Pool, role, resource, action, effect string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM rolepermissions WHERE group_role_id = $1::uuid AND resource = $2 AND action = $3 AND effect = $4`,
		role, resource, action, effect).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func totalRules(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM rolepermissions`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestGrandfatherTicketActions_Integration: a role with write on a ticket
// kind and on the anchor gains transition/assign/change_owner on both
// (and nothing on a plain table); a deny write is copied as a deny; the
// role's members are version-bumped; a second run grants nothing more,
// even for a write grant added in between.
func TestGrandfatherTicketActions_Integration(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()
	resources := []string{"bugs", "tickets"}
	if _, err := pool.Exec(ctx, `INSERT INTO rolepermissions(group_role_id, resource, action, effect, conditions) VALUES
		($1, 'bugs', 'write', 'allow', NULL),
		($1, 'tickets', 'write', 'allow', NULL),
		($1, 'invoices', 'write', 'allow', NULL),
		($2, 'bugs', 'write', 'deny', '{"owner":"self"}')`, azAcmeRole, azGlobexRole); err != nil {
		t.Fatal(err)
	}
	version := func() int {
		var v int
		if err := pool.QueryRow(ctx, `SELECT permission_version FROM users WHERE id = $1`, azManager).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := version()

	if err := grandfatherTicketActions(ctx, pool, resources, quiet()); err != nil {
		t.Fatalf("first run: %v", err)
	}
	for _, res := range resources {
		for _, action := range ticketActions {
			if n := ticketRuleCount(t, pool, azAcmeRole, res, action, "allow"); n != 1 {
				t.Errorf("acme manager holds %d %s %s grants, want 1", n, action, res)
			}
		}
	}
	for _, action := range ticketActions {
		if n := ticketRuleCount(t, pool, azAcmeRole, "invoices", action, "allow"); n != 0 {
			t.Errorf("plain table invoices gained %s", action)
		}
		if n := ticketRuleCount(t, pool, azGlobexRole, "bugs", action, "deny"); n != 1 {
			t.Errorf("globex deny write bugs copied to %d deny %s rules, want 1", n, action)
		}
	}
	var cond string
	if err := pool.QueryRow(ctx,
		`SELECT conditions::text FROM rolepermissions WHERE group_role_id = $1 AND resource = 'bugs' AND action = 'transition'`,
		azGlobexRole).Scan(&cond); err != nil || cond != `{"owner": "self"}` {
		t.Errorf("deny copy conditions = %q, %v; want the write rule's conditions", cond, err)
	}
	if version() <= before {
		t.Error("a member of a role that gained grants was not version-bumped")
	}

	// Second boot: the guard is closed. A write grant added since (an
	// operator's role that deliberately holds write without transition)
	// is never widened.
	if _, err := pool.Exec(ctx,
		`INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1, 'tickets', 'write', 'allow')`,
		azGlobexRole); err != nil {
		t.Fatal(err)
	}
	total := totalRules(t, pool)
	if err := grandfatherTicketActions(ctx, pool, resources, quiet()); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got := totalRules(t, pool); got != total {
		t.Errorf("second run granted %d more rules, want 0", got-total)
	}
	if n := ticketRuleCount(t, pool, azGlobexRole, "tickets", "transition", "allow"); n != 0 {
		t.Error("second run widened a role granted write after the upgrade")
	}
}

// TestGrandfatherTicketActions_FreshInstallGrantsNothing: no rules at all
// (a fresh database before bootstrap) — nothing to grandfather.
func TestGrandfatherTicketActions_FreshInstallGrantsNothing(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `DELETE FROM rolepermissions`); err != nil {
		t.Fatal(err)
	}
	if err := grandfatherTicketActions(ctx, pool, []string{"bugs", "tickets"}, quiet()); err != nil {
		t.Fatal(err)
	}
	if n := totalRules(t, pool); n != 0 {
		t.Errorf("fresh install gained %d rules, want 0", n)
	}
}
