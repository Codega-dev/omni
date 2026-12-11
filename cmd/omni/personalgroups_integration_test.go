//go:build integration

package main

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
	"example.com/omni/gen/parser"
	"example.com/omni/generated/bootstrap"

	"github.com/graphql-go/graphql"
)

func tempFullPool(t *testing.T) *pgxpool.Pool {
	pool := selfMigratePool(t)
	ctx := context.Background()
	bootCfg := testBootConfig(t, "", "")
	if _, err := loadSchemaIR(ctx, pool, shippedSchemaDir, testLogger(), false, bootCfg); err != nil {
		t.Fatal(err)
	}
	if err := bootstrap.Run(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestTempPersonalGroup(t *testing.T) {
	pool := tempFullPool(t)
	ctx := context.Background()
	var orgID, userID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('acme','user','system.acme') RETURNING id::text`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('u@example.com','User','human') RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	var roleID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM grouproles WHERE group_id = (SELECT id FROM groups WHERE path='system'::ltree) AND name='system_admin'`).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid, (SELECT id FROM groups WHERE path='system.acme'::ltree), (SELECT id FROM grouproles WHERE group_id=(SELECT id FROM groups WHERE path='system'::ltree) AND name='system_admin'))`, userID); err != nil {
		t.Fatal(err)
	}
	const dsl = `
table Users {
  id uuid pk default(gen_random_uuid())
  email text ?
  name text ?
  kind text default('human')
}
table Groups {
  id uuid pk default(gen_random_uuid())
  name text
  kind text default('user')
  path ltree ?
  owner_user_id uuid ? ->Users.id
  org_id uuid ? ->Groups.id
}
table GroupRoles {
  id uuid pk default(gen_random_uuid())
  group_id uuid ->Groups.id
  name text
}
table Memberships {
  id uuid pk default(gen_random_uuid())
  user_id uuid ->Users.id
  group_id uuid ->Groups.id
  group_role_id uuid ->GroupRoles.id
}
`
	irSchema, err := parser.Parse("test", []byte(dsl))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := engine.New(engine.Config{IR: irSchema, Pool: pool, Groups: groupResolver(pool), ExtraMutations: graphql.Fields{"ensurePersonalGroup": ensurePersonalGroupField(pool)}})
	if err != nil {
		t.Fatal(err)
	}
	userCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human"})
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: `mutation { ensurePersonalGroup(groupId: "` + orgID + `") }`})
	if len(res.Errors) > 0 {
		t.Fatalf("mutation: %v", res.Errors)
	}
	t.Logf("result=%v", res.Data)
}

func TestTempPersonalVisibility(t *testing.T) {
	pool := tempFullPool(t)
	ctx := context.Background()
	// org
	var orgID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('acme','user','system.acme') RETURNING id::text`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	// user
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('u@example.com','User','human') RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	// role in org with ticket read/write
	var roleID string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'manager') RETURNING id::text`, orgID).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1::uuid,'tickets','read','allow'),($1::uuid,'tickets','write','allow')`, roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, userID, orgID, roleID); err != nil {
		t.Fatal(err)
	}
	// personal group owned by user under org
	personalID := ""
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path, owner_user_id, org_id) VALUES ('personal','personal','system.acme.personal',$1::uuid,$2::uuid) RETURNING id::text`, userID, orgID).Scan(&personalID); err != nil {
		t.Fatal(err)
	}
	// resolvePermissions should reach personal target
	perms := permissions.New(resolvePermissions(pool))
	ok, err := perms.Authorize(ctx, permissions.Request{UserID: userID, ResourceType: "tickets", Action: "read", TargetPath: "system.acme.personal"})
	if err != nil || !ok {
		t.Fatalf("read personal: ok=%v err=%v", ok, err)
	}
	ok, err = perms.Authorize(ctx, permissions.Request{UserID: userID, ResourceType: "tickets", Action: "write", TargetPath: "system.acme.personal"})
	if err != nil || !ok {
		t.Fatalf("write personal: ok=%v err=%v", ok, err)
	}
	// resolveRoleHolders target personal
	held, err := resolveRoleHolders(pool)(ctx, userID, []string{"manager"}, "system.acme.personal")
	if err != nil || len(held) == 0 {
		t.Fatalf("roleholders personal: %v %v", held, err)
	}
	t.Logf("ok held=%v", held)
}
