//go:build integration

// Authorization integration tests: the SQL behind group-anchored writes,
// the operator gate, and plugin identity binding, run against a live
// Postgres. The DSN comes from CODEGEN_TEST_DATABASE_URL (as in
// funnel_integration_test.go) with the database swapped for a scratch
// omni_authz_test database this file creates and drops.
//
//	go test -tags integration ./cmd/omni/ -run Authz -v
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
	"example.com/omni/internal/pluginproto"
)

const authzTestDDL = `
CREATE EXTENSION IF NOT EXISTS ltree;
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE TABLE users(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text UNIQUE, kind text DEFAULT 'human', permission_version int DEFAULT 0, created_at timestamptz DEFAULT now());
CREATE TABLE oauthidentities(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid, provider text, subject text, email text, created_at timestamptz DEFAULT now(), UNIQUE(provider, subject));
CREATE TABLE groups(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text, kind text DEFAULT 'user', path ltree UNIQUE, owner_user_id uuid, org_id uuid);
CREATE TABLE grouproles(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_id uuid, name text, template text, origin uuid);
CREATE TABLE rolepermissions(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_role_id uuid, resource text, action text, effect text, conditions jsonb);
CREATE TABLE memberships(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid, group_id uuid, group_role_id uuid);
CREATE TABLE signuprules(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_id uuid, domain text, effect text, role_id uuid);
CREATE TABLE groupmappings(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), connection text, external_id text, external_name text, group_id uuid, group_role_id uuid);
CREATE TABLE plugins(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text UNIQUE, identity text, version text,
  handlers jsonb, mode text, status text, status_message text, proposed_schema text, config_schema text,
  config jsonb, config_secrets_set jsonb, connected bool DEFAULT false, approved text DEFAULT 'pending',
  declared_permissions jsonb, declared_roles jsonb,
  last_registered_at timestamptz DEFAULT now(), last_seen_at timestamptz DEFAULT now());
CREATE TABLE workflowstates(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), ticket_kind text, name text, category text, state_type text, turn text);
CREATE TABLE workflowtransitions(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), from_state_id uuid, to_state_id uuid, name text, roles jsonb NOT NULL DEFAULT '[]');
CREATE TABLE tickets(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_id uuid, kind text, path ltree, title text, state_id uuid, owner_user_id uuid, created_at timestamptz DEFAULT now(), updated_at timestamptz DEFAULT now());
CREATE TABLE accessrequests_data(id uuid PRIMARY KEY, principal_id uuid, group_role_id uuid, grants jsonb, origin text);
CREATE TABLE ticketcomments(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_id uuid, ticket_id uuid, author_id uuid, body text);
CREATE TABLE invoices(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_id uuid, number text, amount int);
`

const (
	azRoot  = "10000000-0000-0000-0000-000000000001"
	azAcme  = "10000000-0000-0000-0000-000000000002"
	azTeam  = "10000000-0000-0000-0000-000000000003"
	azOther = "10000000-0000-0000-0000-000000000004"
	azTop   = "10000000-0000-0000-0000-000000000005"

	azAdminRole = "20000000-0000-0000-0000-000000000001" // system_admin in root
	azAcmeRole  = "20000000-0000-0000-0000-000000000002" // acme manager
	azFakeAdmin = "20000000-0000-0000-0000-000000000003" // "system_admin" planted in acme

	azAdmin   = "30000000-0000-0000-0000-000000000001"
	azManager = "30000000-0000-0000-0000-000000000002"
	azAuthID  = "30000000-0000-0000-0000-000000000003"
	azWikiID  = "30000000-0000-0000-0000-000000000004"

	azTeamMembership = "40000000-0000-0000-0000-000000000001"

	// Plan 63 tenants and people: Globex mirrors Acme, and Alice, Bob,
	// and Carol are the worked-example users.
	azGlobex      = "10000000-0000-0000-0000-000000000006"
	azGlobexRole  = "20000000-0000-0000-0000-000000000006"
	azGlobexAdmin = "30000000-0000-0000-0000-000000000006"
	azAlice       = "30000000-0000-0000-0000-000000000007"
	azBob         = "30000000-0000-0000-0000-000000000008"
	azCarol       = "30000000-0000-0000-0000-000000000009"
	azPluginUser  = "30000000-0000-0000-0000-000000000010"
)

const authzTestSeed = `
INSERT INTO groups(id, name, kind, path) VALUES
 ('` + azRoot + `', 'system', 'system', 'system'),
 ('` + azAcme + `', 'acme', 'user', 'system.acme'),
 ('` + azTeam + `', 'team', 'user', 'system.acme.team'),
 ('` + azOther + `', 'other', 'user', 'system.other'),
 ('` + azTop + `', 'toporg', 'user', 'toporg');
INSERT INTO grouproles(id, group_id, name) VALUES
 ('` + azAdminRole + `', '` + azRoot + `', 'system_admin'),
 ('` + azAcmeRole + `', '` + azAcme + `', 'manager'),
 ('` + azFakeAdmin + `', '` + azAcme + `', 'system_admin');
INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES
 ('` + azAdminRole + `', 'memberships', 'write', 'allow'),
 ('` + azAcmeRole + `', 'memberships', 'write', 'allow');
INSERT INTO users(id, email, kind) VALUES
 ('` + azAdmin + `', 'admin@example.com', 'human'),
 ('` + azManager + `', 'manager@example.com', 'human'),
 ('` + azAuthID + `', 'auth-plugin@localhost', 'plugin'),
 ('` + azWikiID + `', 'wiki-plugin@localhost', 'plugin');
INSERT INTO memberships(id, user_id, group_id, group_role_id) VALUES
 (gen_random_uuid(), '` + azAdmin + `', '` + azRoot + `', '` + azAdminRole + `'),
 (gen_random_uuid(), '` + azManager + `', '` + azAcme + `', '` + azAcmeRole + `'),
 (gen_random_uuid(), '` + azManager + `', '` + azAcme + `', '` + azFakeAdmin + `'),
 ('` + azTeamMembership + `', '` + azAdmin + `', '` + azTeam + `', '` + azAcmeRole + `');
INSERT INTO plugins(name, identity, approved) VALUES ('auth', '` + azAuthID + `', 'approved'), ('git', NULL, 'approved');
INSERT INTO groups(id, name, kind, path) VALUES
 ('` + azGlobex + `', 'globex', 'user', 'system.globex');
INSERT INTO grouproles(id, group_id, name) VALUES
 ('` + azGlobexRole + `', '` + azGlobex + `', 'manager');
INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES
 ('` + azAcmeRole + `', 'grouproles', 'write', 'allow'),
 ('` + azGlobexRole + `', 'grouproles', 'write', 'allow'),
 ('` + azGlobexRole + `', 'memberships', 'write', 'allow');
INSERT INTO users(id, email, kind) VALUES
 ('` + azGlobexAdmin + `', 'gadmin@example.com', 'human'),
 ('` + azAlice + `', 'alice@example.com', 'human'),
 ('` + azBob + `', 'bob@example.com', 'human'),
 ('` + azCarol + `', 'carol@example.com', 'human'),
 ('` + azPluginUser + `', 'sprocket-plugin@localhost', 'plugin');
INSERT INTO memberships(user_id, group_id, group_role_id) VALUES
 ('` + azGlobexAdmin + `', '` + azGlobex + `', '` + azGlobexRole + `');
INSERT INTO workflowstates(ticket_kind, name, category, state_type, turn) VALUES
 ('accessrequests', 'requested', 'open', 'todo', 'human'),
 ('accessrequests', 'approved', 'done', 'done', 'human'),
 ('accessrequests', 'denied', 'dropped', 'dropped', 'human');
INSERT INTO workflowtransitions(from_state_id, to_state_id, name, roles)
 SELECT f.id, t.id, f.name || ' to ' || t.name, '["kind:human"]' FROM workflowstates f, workflowstates t
 WHERE f.ticket_kind = 'accessrequests' AND t.ticket_kind = 'accessrequests'
   AND f.name = 'requested' AND t.name IN ('approved', 'denied');
`

func writeScopeGateForTest(pool *pgxpool.Pool, eng *permissions.Engine) *moduleGate {
	return moduleWriteGate(
		func(ctx context.Context, userID, resource, action, targetPath string) (bool, error) {
			return eng.Authorize(ctx, permissions.Request{
				UserID: userID, ResourceType: resource, Action: action, TargetPath: targetPath,
			})
		},
		func(ctx context.Context, groupID string) (string, error) {
			var path string
			if err := pool.QueryRow(ctx,
				`SELECT path::text FROM groups WHERE id = $1::uuid`, groupID).Scan(&path); err != nil {
				return "", err
			}
			return path, nil
		},
	)
}

// newAccessRequestID mints a ticket id through the database so tests
// never import uuid for one call.
func newAccessRequestID(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(context.Background(), `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		t.Fatalf("mint ticket id: %v", err)
	}
	return id
}

func authzTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	dsn := os.Getenv("CODEGEN_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@localhost:5432/codegen_engine_test?sslmode=disable"
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Skipf("bad test DSN: %v", err)
	}
	cfg.ConnConfig.Database = "postgres"
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Skipf("no live Postgres: %v", err)
	}
	t.Cleanup(admin.Close)
	if err := admin.Ping(ctx); err != nil {
		t.Skipf("no live Postgres: %v", err)
	}
	if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS omni_authz_test`); err != nil {
		t.Fatalf("drop scratch db: %v", err)
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE omni_authz_test`); err != nil {
		t.Fatalf("create scratch db: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), `DROP DATABASE IF EXISTS omni_authz_test WITH (FORCE)`); err != nil {
			t.Errorf("drop scratch db: %v", err)
		}
	})
	cfg.ConnConfig.Database = "omni_authz_test"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect scratch db: %v", err)
	}
	t.Cleanup(pool.Close)
	for _, sql := range []string{authzTestDDL, authzTestSeed} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("scratch setup: %v", err)
		}
	}
	return pool
}

func TestAuthz_Integration(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()
	perms := permissions.New(resolvePermissions(pool))
	allowed := func(user, target string) bool {
		ok, err := perms.Authorize(ctx, permissions.Request{UserID: user, ResourceType: "memberships", Action: "write", TargetPath: target})
		if err != nil {
			t.Fatalf("Authorize: %v", err)
		}
		return ok
	}

	t.Run("a subgroup grant reaches only its subtree", func(t *testing.T) {
		if !allowed(azManager, "system.acme.team") {
			t.Error("manager denied inside system.acme")
		}
		for _, target := range []string{"system", "system.other", "toporg"} {
			if allowed(azManager, target) {
				t.Errorf("manager's acme grant reached %s", target)
			}
		}
		if !allowed(azManager, "") {
			t.Error("an unanchored check is still satisfied by a grant anywhere")
		}
	})

	t.Run("a root grant reaches every tree", func(t *testing.T) {
		for _, target := range []string{"system", "system.other", "toporg"} {
			if !allowed(azAdmin, target) {
				t.Errorf("root admin denied at %s", target)
			}
		}
	})

	t.Run("visibility expands down through the real resolver", func(t *testing.T) {
		// The same tree through groupResolver: a membership in acme
		// reaches acme and every child beneath it, but neither the
		// parent, the sibling tree, nor another top-level tree. A
		// membership in a leaf reaches only the leaf — never its
		// parent or its sibling.
		var sales, support, leaf, branch string
		if err := pool.QueryRow(ctx,
			`INSERT INTO groups(name, kind, path) VALUES ('sales', 'user', 'system.acme.sales') RETURNING id::text`).Scan(&sales); err != nil {
			t.Fatalf("seed sales: %v", err)
		}
		if err := pool.QueryRow(ctx,
			`INSERT INTO groups(name, kind, path) VALUES ('support', 'user', 'system.acme.support') RETURNING id::text`).Scan(&support); err != nil {
			t.Fatalf("seed support: %v", err)
		}
		if err := pool.QueryRow(ctx,
			`INSERT INTO users(email, kind) VALUES ('leaf@example.com', 'human') RETURNING id::text`).Scan(&leaf); err != nil {
			t.Fatalf("seed leaf user: %v", err)
		}
		if err := pool.QueryRow(ctx,
			`INSERT INTO users(email, kind) VALUES ('branch@example.com', 'human') RETURNING id::text`).Scan(&branch); err != nil {
			t.Fatalf("seed branch user: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1, $2::uuid, $3)`, leaf, azTeam, azAcmeRole); err != nil {
			t.Fatalf("seed leaf membership: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1, $2::uuid, $3)`, branch, azAcme, azAcmeRole); err != nil {
			t.Fatalf("seed branch membership: %v", err)
		}
		resolve := groupResolver(pool)
		asSet := func(s []string) map[string]bool {
			m := make(map[string]bool, len(s))
			for _, g := range s {
				m[g] = true
			}
			return m
		}

		leafSet, err := resolve(auth.WithUser(ctx, auth.User{ID: leaf, Kind: "human"}))
		if err != nil {
			t.Fatalf("resolve leaf: %v", err)
		}
		if len(leafSet.Direct) != 1 || leafSet.Direct[0] != azTeam {
			t.Errorf("leaf Direct = %v, want [%s]", leafSet.Direct, azTeam)
		}
		leafVis := asSet(leafSet.Visible)
		if len(leafVis) != 1 || !leafVis[azTeam] {
			t.Errorf("leaf Visible = %v, want only the leaf itself", leafSet.Visible)
		}
		for _, g := range []string{azAcme, sales, support, azOther, azRoot, azTop} {
			if leafVis[g] {
				t.Errorf("leaf membership in acme.team sees %s", g)
			}
		}

		branchSet, err := resolve(auth.WithUser(ctx, auth.User{ID: branch, Kind: "human"}))
		if err != nil {
			t.Fatalf("resolve branch: %v", err)
		}
		if len(branchSet.Direct) != 1 || branchSet.Direct[0] != azAcme {
			t.Errorf("branch Direct = %v, want [%s]", branchSet.Direct, azAcme)
		}
		branchVis := asSet(branchSet.Visible)
		for _, g := range []string{azAcme, azTeam, sales, support} {
			if !branchVis[g] {
				t.Errorf("acme membership should see %s, Visible = %v", g, branchSet.Visible)
			}
		}
		for _, g := range []string{azOther, azRoot, azTop} {
			if branchVis[g] {
				t.Errorf("acme membership reaches %s", g)
			}
		}

		anonSet, err := resolve(ctx)
		if err != nil {
			t.Fatalf("resolve unauthenticated: %v", err)
		}
		if anonSet.Direct == nil || anonSet.Visible == nil {
			t.Errorf("unauthenticated sets must be empty, not nil: %+v", anonSet)
		}
		if len(anonSet.Direct) != 0 || len(anonSet.Visible) != 0 {
			t.Errorf("unauthenticated caller sees groups: %+v", anonSet)
		}
	})

	t.Run("ancestors reach up through the real resolver", func(t *testing.T) {
		// The same one query returns the groups strictly above each
		// membership: a member of acme.team has acme and system above
		// it, never the sibling tree, another top-level tree, or the
		// leaf itself; Direct and Visible stay the leaf alone.
		var up string
		if err := pool.QueryRow(ctx,
			`INSERT INTO users(email, kind) VALUES ('up@example.com', 'human') RETURNING id::text`).Scan(&up); err != nil {
			t.Fatalf("seed user: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1, $2::uuid, $3)`, up, azTeam, azAcmeRole); err != nil {
			t.Fatalf("seed membership: %v", err)
		}
		set, err := groupResolver(pool)(auth.WithUser(ctx, auth.User{ID: up, Kind: "human"}))
		if err != nil {
			t.Fatalf("resolve: %v", err)
		}
		if len(set.Direct) != 1 || set.Direct[0] != azTeam || len(set.Visible) != 1 || set.Visible[0] != azTeam {
			t.Errorf("Direct/Visible = %v/%v, want the leaf alone", set.Direct, set.Visible)
		}
		got := map[string]bool{}
		for _, g := range set.Ancestors {
			if got[g] {
				t.Errorf("Ancestors repeats %s: %v", g, set.Ancestors)
			}
			got[g] = true
		}
		if len(got) != 2 || !got[azAcme] || !got[azRoot] {
			t.Errorf("Ancestors = %v, want acme and system", set.Ancestors)
		}
		anon, err := groupResolver(pool)(ctx)
		if err != nil {
			t.Fatalf("resolve unauthenticated: %v", err)
		}
		if anon.Ancestors == nil || len(anon.Ancestors) != 0 {
			t.Errorf("unauthenticated Ancestors = %#v, want empty, not nil", anon.Ancestors)
		}
	})

	t.Run("the operator gate needs system_admin in the root group", func(t *testing.T) {
		gate := &adminGate{pool: pool}
		if !gate.hasSystemAdmin(ctx, azAdmin) {
			t.Error("root system_admin refused")
		}
		if gate.hasSystemAdmin(ctx, azManager) {
			t.Error("a role named system_admin in a subgroup passed the operator gate")
		}
	})

	scope := writeScope{db: pool}
	t.Run("write scope resolves anchors from the database", func(t *testing.T) {
		// azTeamMembership holds acme's manager role, so moving it to
		// azOther is refused by the role-group invariant before the
		// anchor is resolved; the anchor behaviour is pinned with a
		// membership whose role lives in the destination group.
		if _, err := scope.TargetPaths(ctx, "memberships", azTeamMembership, map[string]any{"group_id": azOther}); err == nil ||
			!strings.Contains(err.Error(), `"manager" is defined in group system.acme, not in system.other`) {
			t.Errorf("moving a membership with a foreign role: %v", err)
		}
		var moveID string
		if err := pool.QueryRow(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid, $2::uuid, $3::uuid) RETURNING id::text`, azAlice, azAcme, azAcmeRole).Scan(&moveID); err != nil {
			t.Fatal(err)
		}
		paths, err := scope.TargetPaths(ctx, "memberships", moveID, map[string]any{"group_id": azAcme})
		if err != nil || len(paths) != 2 || paths[0] != "system.acme" || paths[1] != "system.acme" {
			t.Errorf("membership move paths = %v, %v", paths, err)
		}
		if _, err := scope.TargetPaths(ctx, "grouproles", nil, map[string]any{"name": "system_admin", "group_id": azAcme}); err == nil {
			t.Error("system_admin outside the root group was accepted")
		}
		if paths, err := scope.TargetPaths(ctx, "users", nil, map[string]any{"email": "x@y"}); err != nil || len(paths) != 1 || paths[0] != "system" {
			t.Errorf("identity-table writes anchor at root for every caller: %v, %v", paths, err)
		}
	})

	t.Run("email linking is case-insensitive and gated", func(t *testing.T) {
		h := &oidcHandler{pool: pool, log: slog.Default()}
		link := func(provider, email, subject string) (auth.User, error) {
			return h.findOrLink(ctx, provider, auth.Identity{Subject: subject, Email: email, EmailVerified: true})
		}
		// findOrLink never links by email alone (oidc.go's invariant):
		// an identity without a (provider, subject) link resolves only
		// through an allow rule, and then to a newly created user. Seed
		// an allow rule for a fresh address and check the case-folded
		// creation; the existing manager's unlinked identity is
		// refused, not linked by email.
		if _, err := pool.Exec(ctx, `INSERT INTO signuprules(group_id, domain, effect) VALUES ($1::uuid, 'new@example.com', 'allow')`, azAcme); err != nil {
			t.Fatal(err)
		}
		u, err := link("google", "NEW@Example.COM", "g-new")
		if err != nil || u.ID == "" || u.Kind != "human" {
			t.Errorf("an ordinary account must resolve case-insensitively: %+v, %v", u, err)
		}
		var stored string
		if err := pool.QueryRow(ctx, `SELECT email FROM users WHERE id = $1::uuid`, u.ID).Scan(&stored); err != nil || stored != "new@example.com" {
			t.Errorf("stored email = %q (%v), want lowercased", stored, err)
		}
		if _, err := link("google", "MANAGER@Example.COM", "g-manager"); !errors.Is(err, errSSONotAllowed) {
			t.Errorf("an existing account was linked by email alone: %v", err)
		}
		for _, c := range []struct{ provider, email, why string }{
			{"google", "admin@example.com", "a root-group member"},
			{"google", "auth-plugin@localhost", "a plugin service account"},
			{"okta", "manager@example.com", "an untrusted provider"},
		} {
			if _, err := link(c.provider, c.email, "s-"+c.provider+c.email); !errors.Is(err, errSSONotAllowed) {
				t.Errorf("%s was linked by email: %v", c.why, err)
			}
		}
	})

	t.Run("boot lowercases emails without merging accounts", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `INSERT INTO users(email) VALUES ('Mixed@Example.com'), ('dup@example.com'), ('DUP@example.com')`); err != nil {
			t.Fatal(err)
		}
		if err := normalizeUserEmails(ctx, pool, slog.Default()); err != nil {
			t.Fatalf("normalizeUserEmails: %v", err)
		}
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE email = 'mixed@example.com'`).Scan(&n); err != nil || n != 1 {
			t.Errorf("mixed-case email not lowercased: %d, %v", n, err)
		}
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM users WHERE lower(email) = 'dup@example.com'`).Scan(&n); err != nil || n != 2 {
			t.Errorf("colliding addresses must be left for an operator to merge: %d, %v", n, err)
		}
	})

	t.Run("a plugin row binds its first identity", func(t *testing.T) {
		store := newPluginStore(pool, slog.Default())
		if store.IdentityMayRegister("git", azAuthID) {
			t.Error("the auth plugin's account bound the unbound git row")
		}
		store.Registered(engine.PluginRegistration{PluginID: "c1", Name: "auth", Identity: azWikiID, Mode: engine.ModeExclusive, Status: engine.StatusReady})
		var bound string
		if err := pool.QueryRow(ctx, `SELECT identity FROM plugins WHERE name = 'auth'`).Scan(&bound); err != nil {
			t.Fatal(err)
		}
		if bound != azAuthID {
			t.Errorf("an announcement rewrote the bound identity to %s", bound)
		}
		if store.IdentityMayRegister("auth", azWikiID) {
			t.Error("another identity may register a bound name")
		}
		if !store.IdentityMayRegister("auth", azAuthID) {
			t.Error("the bound identity is refused")
		}
	})

	t.Run("module enable scopes tenant roles", func(t *testing.T) {
		// The accounting module ships two role templates; enabling it
		// for Acme and Globex instantiates them in each group only.
		if _, err := pool.Exec(ctx, `INSERT INTO plugins(name, handlers, declared_roles) VALUES ('accounting',
			'["accounting.list","accounting.post"]',
			'[{"name":"accounting_user","grants":[
				{"resource":"invoices","action":"read"},
				{"resource":"invoices","action":"write"},
				{"resource":"handler:accounting.list","action":"invoke"},
				{"resource":"handler:accounting.post","action":"invoke"}]},
			{"name":"accounting_admin","grants":[
				{"resource":"invoices","action":"delete"},
				{"resource":"handler:accounting.*","action":"invoke"}]}]')`); err != nil {
			t.Fatalf("seed accounting plugin: %v", err)
		}
		store := newPluginStore(pool, slog.Default())
		store.invalidate = perms.Invalidate
		if _, _, err := store.instantiateRoles(ctx, "accounting", azAcme); err != nil {
			t.Fatalf("enable for Acme: %v", err)
		}
		if _, _, err := store.instantiateRoles(ctx, "accounting", azGlobex); err != nil {
			t.Fatalf("enable for Globex: %v", err)
		}
		var n int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM grouproles WHERE template LIKE 'accounting/%' AND group_id <> $1::uuid AND group_id <> $2::uuid`,
			azAcme, azGlobex).Scan(&n); err != nil || n != 0 {
			t.Errorf("instantiated roles outside the enabled groups: %d, %v", n, err)
		}
		// Alice (Acme, accounting_user) lists Acme invoices and invokes
		// accounting.list; Bob (Acme, member) is denied both; Carol
		// (Globex, accounting_user) lists only Globex invoices.
		var acmeUser, globexUser string
		if err := pool.QueryRow(ctx,
			`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = 'accounting_user'`,
			azAcme).Scan(&acmeUser); err != nil {
			t.Fatalf("acme accounting_user: %v", err)
		}
		if err := pool.QueryRow(ctx,
			`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = 'accounting_user'`,
			azGlobex).Scan(&globexUser); err != nil {
			t.Fatalf("globex accounting_user: %v", err)
		}
		var memberRole string
		if err := pool.QueryRow(ctx,
			`INSERT INTO grouproles (group_id, name) VALUES ($1::uuid, 'member') RETURNING id::text`,
			azAcme).Scan(&memberRole); err != nil {
			t.Fatalf("seed member role: %v", err)
		}
		for _, m := range [][3]string{
			{azAlice, azAcme, acmeUser}, {azBob, azAcme, memberRole}, {azCarol, azGlobex, globexUser},
		} {
			if _, err := pool.Exec(ctx,
				`INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`,
				m[0], m[1], m[2]); err != nil {
				t.Fatalf("seed membership: %v", err)
			}
		}
		may := func(user, resource, action, target string) bool {
			ok, err := perms.Authorize(ctx, permissions.Request{UserID: user, ResourceType: resource, Action: action, TargetPath: target})
			if err != nil {
				t.Fatalf("Authorize: %v", err)
			}
			return ok
		}
		if !may(azAlice, "invoices", "read", "system.acme") {
			t.Error("Alice (Acme, accounting_user) denied Acme invoices")
		}
		if !may(azAlice, "handler:accounting.list", "invoke", "system.acme") {
			t.Error("Alice denied invoke accounting.list")
		}
		if may(azBob, "invoices", "read", "system.acme") {
			t.Error("Bob (Acme, member) reads Acme invoices")
		}
		if may(azBob, "handler:accounting.list", "invoke", "system.acme") {
			t.Error("Bob (Acme, member) invokes accounting.list")
		}
		if !may(azCarol, "invoices", "read", "system.globex") {
			t.Error("Carol (Globex, accounting_user) denied Globex invoices")
		}
		if may(azCarol, "invoices", "read", "system.acme") {
			t.Error("Carol reads Acme invoices")
		}
		// A Globex admin cannot enable the module for Acme: the gate is
		// the ordinary write scope, and their grant stops at Globex.
		mod := writeScopeGateForTest(pool, perms)
		if ok, _, _ := mod.allowed(ctx, azManager, azAcme); !ok {
			t.Error("an Acme admin cannot enable the module for Acme")
		}
		if ok, _, _ := mod.allowed(ctx, azGlobexAdmin, azAcme); ok {
			t.Error("a Globex admin may enable the module for Acme")
		}
	})

	t.Run("access requests materialise", func(t *testing.T) {
		store := newPluginStore(pool, slog.Default())
		store.invalidate = perms.Invalidate
		var requested string
		if err := pool.QueryRow(ctx,
			`SELECT id::text FROM workflowstates WHERE ticket_kind = 'accessrequests' AND name = 'requested'`).Scan(&requested); err != nil {
			t.Fatalf("requested state: %v", err)
		}
		fileTicket := func(principal, role, grants, origin string) string {
			id := newAccessRequestID(t, pool)
			path := strings.ReplaceAll(id, "-", "_")
			var roleArg, grantsArg any
			if role != "" {
				roleArg = role
			}
			if grants != "" {
				grantsArg = grants
			}
			if _, err := pool.Exec(ctx,
				`INSERT INTO tickets (id, group_id, kind, path, title, state_id, owner_user_id) VALUES ($1::uuid, $2::uuid, 'accessrequests', $3::ltree, 'request', $4::uuid, $5::uuid)`,
				id, azAcme, path, requested, principal); err != nil {
				t.Fatalf("file ticket: %v", err)
			}
			if _, err := pool.Exec(ctx,
				`INSERT INTO accessrequests_data (id, principal_id, group_role_id, grants, origin) VALUES ($1::uuid, $2::uuid, $3::uuid, $4::jsonb, $5)`,
				id, principal, roleArg, grantsArg, origin); err != nil {
				t.Fatalf("file request: %v", err)
			}
			return id
		}
		var acmeUser string
		if err := pool.QueryRow(ctx,
			`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = 'accounting_user'`,
			azAcme).Scan(&acmeUser); err != nil {
			t.Fatalf("acme accounting_user: %v", err)
		}
		// A human role request approved as membership grants exactly
		// that role: Bob can now read Acme invoices.
		roleTicket := fileTicket(azBob, acmeUser, "", "human")
		if _, err := store.approveAccessRequest(ctx, roleTicket, "membership", ""); err != nil {
			t.Fatalf("approve membership: %v", err)
		}
		var members int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM memberships WHERE user_id = $1::uuid AND group_role_id = $2::uuid`,
			azBob, acmeUser).Scan(&members); err != nil || members != 1 {
			t.Fatalf("membership = %d, %v; want exactly the one row", members, err)
		}
		if ok, err := perms.Authorize(ctx, permissions.Request{UserID: azBob, ResourceType: "invoices", Action: "read", TargetPath: "system.acme"}); err != nil || !ok {
			t.Errorf("Bob denied Acme invoices after approval: %v", err)
		}
		// A grants request approved as new_role leaves an exception
		// role with origin set, and the principal is a member of it.
		grantsTicket := fileTicket(azAlice, "", `[{"resource":"invoices","action":"approve"}]`, "human")
		res, err := store.approveAccessRequest(ctx, grantsTicket, "new_role", "")
		if err != nil {
			t.Fatalf("approve new_role: %v", err)
		}
		roleName, _ := res["role"].(string)
		var origin string
		if err := pool.QueryRow(ctx,
			`SELECT origin::text FROM grouproles WHERE name = $1 AND group_id = $2::uuid`,
			roleName, azAcme).Scan(&origin); err != nil || origin != grantsTicket {
			t.Fatalf("exception role origin = %q, %v; want the ticket", origin, err)
		}
		// A grants request approved as extend_role reports the member
		// count of the role it folds into.
		var memberRole string
		if err := pool.QueryRow(ctx,
			`SELECT id::text FROM grouproles WHERE group_id = $1::uuid AND name = 'member'`,
			azAcme).Scan(&memberRole); err != nil {
			t.Fatalf("member role: %v", err)
		}
		extendTicket := fileTicket(azAlice, "", `[{"resource":"invoices","action":"audit"}]`, "human")
		res, err = store.approveAccessRequest(ctx, extendTicket, "extend_role", memberRole)
		if err != nil {
			t.Fatalf("approve extend_role: %v", err)
		}
		if res["members"] != 1 {
			t.Errorf("members = %v, want 1 (Bob holds member)", res["members"])
		}
		// A plugin registering with an undeclared need has one open
		// AccessRequests ticket in system whose approval clears
		// needs-permissions; re-registering files no second ticket.
		store.Registered(engine.PluginRegistration{
			PluginID: "c-sprocket", Name: "sprocket", Identity: azPluginUser,
			Permissions: []pluginproto.Grant{{Resource: "tickets", Action: "read"}},
			Status:      engine.StatusReady,
		})
		var open int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM tickets t JOIN accessrequests_data a ON a.id = t.id
			  JOIN workflowstates w ON w.id = t.state_id
			 WHERE t.kind = 'accessrequests' AND a.origin = 'plugin' AND a.principal_id = $1::uuid AND w.name = 'requested'`,
			azPluginUser).Scan(&open); err != nil || open != 1 {
			t.Fatalf("open plugin requests = %d, %v; want one", open, err)
		}
		store.Registered(engine.PluginRegistration{
			PluginID: "c-sprocket2", Name: "sprocket", Identity: azPluginUser,
			Permissions: []pluginproto.Grant{{Resource: "tickets", Action: "read"}},
			Status:      engine.StatusReady,
		})
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM tickets t JOIN accessrequests_data a ON a.id = t.id
			  JOIN workflowstates w ON w.id = t.state_id
			 WHERE t.kind = 'accessrequests' AND a.origin = 'plugin' AND a.principal_id = $1::uuid AND w.name = 'requested'`,
			azPluginUser).Scan(&open); err != nil || open != 1 {
			t.Fatalf("re-register filed a second ticket: %d, %v", open, err)
		}
		var ticketID, status string
		if err := pool.QueryRow(ctx,
			`SELECT t.id::text FROM tickets t JOIN accessrequests_data a ON a.id = t.id
			  JOIN workflowstates w ON w.id = t.state_id
			 WHERE t.kind = 'accessrequests' AND a.origin = 'plugin' AND a.principal_id = $1::uuid AND w.name = 'requested'`,
			azPluginUser).Scan(&ticketID); err != nil {
			t.Fatalf("open ticket: %v", err)
		}
		var pluginRole string
		if err := pool.QueryRow(ctx,
			`SELECT gr.id::text FROM grouproles gr JOIN groups g ON g.id = gr.group_id WHERE g.path = 'system' AND gr.name = 'plugin:sprocket'`).Scan(&pluginRole); err != nil {
			t.Fatalf("plugin role: %v", err)
		}
		if _, err := store.approveAccessRequest(ctx, ticketID, "extend_role", pluginRole); err != nil {
			t.Fatalf("approve plugin request: %v", err)
		}
		if err := pool.QueryRow(ctx,
			`SELECT status FROM plugins WHERE name = 'sprocket'`).Scan(&status); err != nil || status != "ready" {
			t.Fatalf("plugin status = %q, %v; want ready", status, err)
		}
	})
}
