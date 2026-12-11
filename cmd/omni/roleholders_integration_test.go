//go:build integration

// Role-holder integration tests: resolveRoleHolders returns the caller's
// memberships whose group is the target group, an ancestor of it, or the
// root system group, joined to GroupRoles on name = ANY(names). Run
// against a live Postgres on CODEGEN_TEST_DATABASE_URL with a scratch
// codegen_roleholders_test database this file creates and drops.
//
//	go test -tags integration ./cmd/omni/ -run RoleHolders -v
package main

import (
	"context"
	"os"
	"sort"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const roleholdersTestDDL = `
CREATE EXTENSION IF NOT EXISTS ltree;
CREATE EXTENSION IF NOT EXISTS pgcrypto;
CREATE TABLE users(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text UNIQUE, kind text DEFAULT 'human');
CREATE TABLE groups(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text, kind text DEFAULT 'user', path ltree UNIQUE, owner_user_id uuid, org_id uuid);
CREATE TABLE grouproles(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_id uuid, name text);
CREATE TABLE memberships(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid, group_id uuid, group_role_id uuid);
`

const (
	rhRoot  = "10000000-0000-0000-0000-0000000000a1"
	rhAcme  = "10000000-0000-0000-0000-0000000000a2"
	rhTeam  = "10000000-0000-0000-0000-0000000000a3"
	rhOther = "10000000-0000-0000-0000-0000000000a4"

	rhTeamRole   = "20000000-0000-0000-0000-0000000000a1"
	rhAcmeRole   = "20000000-0000-0000-0000-0000000000a2"
	rhSystemRole = "20000000-0000-0000-0000-0000000000a3"
	rhOtherRole  = "20000000-0000-0000-0000-0000000000a4"

	rhUser = "30000000-0000-0000-0000-0000000000a1"
)

const roleholdersTestSeed = `
INSERT INTO groups(id, name, path) VALUES
 ('` + rhRoot + `', 'system', 'system'),
 ('` + rhAcme + `', 'acme', 'system.acme'),
 ('` + rhTeam + `', 'team', 'system.acme.team'),
 ('` + rhOther + `', 'other', 'system.other');
INSERT INTO grouproles(id, group_id, name) VALUES
 ('` + rhTeamRole + `', '` + rhTeam + `', 'teammate'),
 ('` + rhAcmeRole + `', '` + rhAcme + `', 'reviewer'),
 ('` + rhSystemRole + `', '` + rhRoot + `', 'auditor'),
 ('` + rhOtherRole + `', '` + rhOther + `', 'outsider');
INSERT INTO users(id, email, kind) VALUES
 ('` + rhUser + `', 'rh@example.com', 'human');
INSERT INTO memberships(user_id, group_id, group_role_id) VALUES
 ('` + rhUser + `', '` + rhTeam + `', '` + rhTeamRole + `'),
 ('` + rhUser + `', '` + rhAcme + `', '` + rhAcmeRole + `'),
 ('` + rhUser + `', '` + rhRoot + `', '` + rhSystemRole + `'),
 ('` + rhUser + `', '` + rhOther + `', '` + rhOtherRole + `');
`

func roleholdersTestPool(t *testing.T) *pgxpool.Pool {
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
	if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS codegen_roleholders_test`); err != nil {
		t.Fatalf("drop scratch db: %v", err)
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE codegen_roleholders_test`); err != nil {
		t.Fatalf("create scratch db: %v", err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), `DROP DATABASE IF EXISTS codegen_roleholders_test WITH (FORCE)`); err != nil {
			t.Errorf("drop scratch db: %v", err)
		}
	})
	cfg.ConnConfig.Database = "codegen_roleholders_test"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect scratch db: %v", err)
	}
	t.Cleanup(pool.Close)
	for _, sql := range []string{roleholdersTestDDL, roleholdersTestSeed} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatalf("scratch setup: %v", err)
		}
	}
	return pool
}

func TestRoleHolders_Integration(t *testing.T) {
	pool := roleholdersTestPool(t)
	ctx := context.Background()
	held := resolveRoleHolders(pool)

	names := []string{"teammate", "reviewer", "auditor", "outsider", "nobody"}
	got, err := held(ctx, rhUser, names, "system.acme.team")
	if err != nil {
		t.Fatalf("resolveRoleHolders: %v", err)
	}
	sort.Strings(got)
	want := []string{"auditor", "reviewer", "teammate"}
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("held = %v, want %v (target group, ancestor, and system; not the unrelated group)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("held = %v, want %v (target group, ancestor, and system; not the unrelated group)", got, want)
		}
	}

	t.Run("unrelated group reaches nothing", func(t *testing.T) {
		got, err := held(ctx, rhUser, []string{"outsider"}, "system.acme.team")
		if err != nil {
			t.Fatalf("resolveRoleHolders: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("held = %v, want [] (outsider lives only in system.other)", got)
		}
	})

	t.Run("target group alone admits its own role", func(t *testing.T) {
		got, err := held(ctx, rhUser, []string{"teammate", "outsider"}, "system.other")
		if err != nil {
			t.Fatalf("resolveRoleHolders: %v", err)
		}
		if len(got) != 1 || got[0] != "outsider" {
			t.Errorf("held = %v, want [outsider]", got)
		}
	})

	t.Run("no authenticated user holds nothing", func(t *testing.T) {
		got, err := held(ctx, "", names, "system.acme.team")
		if err != nil {
			t.Fatalf("resolveRoleHolders: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("held = %v, want []", got)
		}
	})

	t.Run("empty group path holds nothing", func(t *testing.T) {
		got, err := held(ctx, rhUser, names, "")
		if err != nil {
			t.Fatalf("resolveRoleHolders: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("held = %v, want [] (no target group, fail closed)", got)
		}
	})

	t.Run("empty name list holds nothing", func(t *testing.T) {
		got, err := held(ctx, rhUser, nil, "system.acme.team")
		if err != nil {
			t.Fatalf("resolveRoleHolders: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("held = %v, want []", got)
		}
	})
}
