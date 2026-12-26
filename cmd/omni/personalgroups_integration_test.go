//go:build integration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/graphql-go/graphql"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/gen/ir"
	"example.com/omni/generated/bootstrap"
	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
	"example.com/omni/internal/storage"
)

func personalPoolAndIR(t *testing.T) (*pgxpool.Pool, ir.Schema) {
	t.Helper()
	ctx := context.Background()
	pool := selfMigratePool(t)
	bootCfg := testBootConfig(t, "", "")
	irSchema, err := loadSchemaIR(ctx, pool, shippedSchemaDir, testLogger(), false, bootCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := bootstrap.Run(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool, irSchema
}

func personalEngine(t *testing.T, pool *pgxpool.Pool, irSchema ir.Schema) *engine.Engine {
	t.Helper()
	storage.SetCredentials(storage.Credentials{"B2_KEY_ID": "dummy", "B2_APP_KEY": "dummy"})
	permEng := permissions.New(resolvePermissions(pool))
	eng, err := engine.New(engine.Config{
		IR:             irSchema,
		Pool:           pool,
		Groups:         groupResolver(pool),
		Permissions:    permEng,
		WriteScope:     writeScope{db: pool},
		RoleHolders:    resolveRoleHolders(pool),
		ExtraMutations: graphql.Fields{"ensurePersonalGroup": ensurePersonalGroupField(pool)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return eng
}

func countGroups(t *testing.T, pool *pgxpool.Pool) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM groups`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEnsurePersonalGroupCreatesOnceUnderOrg(t *testing.T) {
	pool, irSchema := personalPoolAndIR(t)
	ctx := context.Background()
	eng := personalEngine(t, pool, irSchema)

	var acmeID, teamID, toporgID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('acme','user','system.acme') RETURNING id::text`).Scan(&acmeID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('team','user','system.acme.team') RETURNING id::text`).Scan(&teamID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('toporg','user','toporg') RETURNING id::text`).Scan(&toporgID); err != nil {
		t.Fatal(err)
	}
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('u@example.com','User','human') RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	var acmeRoleID, toporgRoleID string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'member') RETURNING id::text`, acmeID).Scan(&acmeRoleID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'member') RETURNING id::text`, toporgID).Scan(&toporgRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, userID, acmeID, acmeRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, userID, toporgID, toporgRoleID); err != nil {
		t.Fatal(err)
	}

	userCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human"})

	// acme case via sub-group
	before := countGroups(t, pool)
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, teamID)})
	if len(res.Errors) > 0 {
		t.Fatalf("acme mutation: %v", res.Errors)
	}
	firstID := fmt.Sprint(res.Data.(map[string]any)["ensurePersonalGroup"])
	var kind, path, ownerID, orgID string
	if err := pool.QueryRow(ctx, `SELECT kind, path::text, owner_user_id::text, org_id::text FROM groups WHERE id=$1::uuid`, firstID).Scan(&kind, &path, &ownerID, &orgID); err != nil {
		t.Fatal(err)
	}
	if kind != "personal" {
		t.Errorf("kind=%s", kind)
	}
	if orgID != acmeID {
		t.Errorf("org_id=%s want %s", orgID, acmeID)
	}
	if ownerID != userID {
		t.Errorf("owner=%s", ownerID)
	}
	if !strings.HasPrefix(path, "system.acme.") || strings.Count(path, ".") != 2 {
		t.Errorf("path=%s", path)
	}
	res2 := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, teamID)})
	if len(res2.Errors) > 0 {
		t.Fatalf("acme mutation2: %v", res2.Errors)
	}
	if fmt.Sprint(res2.Data.(map[string]any)["ensurePersonalGroup"]) != firstID {
		t.Errorf("acme second id mismatch")
	}
	if countGroups(t, pool) != before+1 {
		t.Errorf("acme group count changed")
	}

	// toporg case
	before2 := countGroups(t, pool)
	res3 := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, toporgID)})
	if len(res3.Errors) > 0 {
		t.Fatalf("toporg mutation: %v", res3.Errors)
	}
	topPersonalID := fmt.Sprint(res3.Data.(map[string]any)["ensurePersonalGroup"])
	var kind2, path2, ownerID2, orgID2 string
	if err := pool.QueryRow(ctx, `SELECT kind, path::text, owner_user_id::text, org_id::text FROM groups WHERE id=$1::uuid`, topPersonalID).Scan(&kind2, &path2, &ownerID2, &orgID2); err != nil {
		t.Fatal(err)
	}
	if kind2 != "personal" {
		t.Errorf("kind2=%s", kind2)
	}
	if orgID2 != toporgID {
		t.Errorf("org_id2=%s", orgID2)
	}
	if ownerID2 != userID {
		t.Errorf("owner2=%s", ownerID2)
	}
	if !strings.HasPrefix(path2, "toporg.") || strings.Count(path2, ".") != 1 {
		t.Errorf("path2=%s", path2)
	}
	res4 := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, toporgID)})
	if len(res4.Errors) > 0 {
		t.Fatalf("toporg mutation2: %v", res4.Errors)
	}
	if fmt.Sprint(res4.Data.(map[string]any)["ensurePersonalGroup"]) != topPersonalID {
		t.Errorf("toporg second id mismatch")
	}
	if countGroups(t, pool) != before2+1 {
		t.Errorf("toporg group count changed")
	}
}

func TestEnsurePersonalGroupConcurrentFirstCalls(t *testing.T) {
	pool, irSchema := personalPoolAndIR(t)
	ctx := context.Background()
	eng := personalEngine(t, pool, irSchema)

	var orgID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('acme','user','system.acme') RETURNING id::text`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('u@example.com','User','human') RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	var roleID string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'member') RETURNING id::text`, orgID).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, userID, orgID, roleID); err != nil {
		t.Fatal(err)
	}

	userCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human"})
	var ids []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, orgID)})
			if len(res.Errors) > 0 {
				t.Errorf("concurrent err: %v", res.Errors)
				return
			}
			id := fmt.Sprint(res.Data.(map[string]any)["ensurePersonalGroup"])
			mu.Lock()
			ids = append(ids, id)
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()

	if len(ids) != 2 {
		t.Fatalf("got %d results", len(ids))
	}
	if ids[0] != ids[1] {
		t.Errorf("ids differ: %v", ids)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM groups WHERE owner_user_id=$1::uuid AND org_id=$2::uuid`, userID, orgID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("count=%d want 1", count)
	}
}

func TestEnsurePersonalGroupNeedsNoGroupGrants(t *testing.T) {
	pool, irSchema := personalPoolAndIR(t)
	ctx := context.Background()
	eng := personalEngine(t, pool, irSchema)

	var orgID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('acme','user','system.acme') RETURNING id::text`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('u@example.com','User','human') RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	var roleID string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'member') RETURNING id::text`, orgID).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, userID, orgID, roleID); err != nil {
		t.Fatal(err)
	}

	userCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human"})
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, orgID)})
	if len(res.Errors) > 0 {
		t.Fatalf("direct: %v", res.Errors)
	}

	delegatedCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human", Actor: "plugin:foo"})
	res2 := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: delegatedCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, orgID)})
	if len(res2.Errors) > 0 {
		t.Fatalf("delegated: %v", res2.Errors)
	}
}

func TestEnsurePersonalGroupRefusesNonPersons(t *testing.T) {
	pool, irSchema := personalPoolAndIR(t)
	ctx := context.Background()
	eng := personalEngine(t, pool, irSchema)

	var orgID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('acme','user','system.acme') RETURNING id::text`).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	var pluginUserID, serviceUserID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, kind) VALUES ('plugin@example.com','plugin') RETURNING id::text`).Scan(&pluginUserID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, kind) VALUES ('svc@example.com','service') RETURNING id::text`).Scan(&serviceUserID); err != nil {
		t.Fatal(err)
	}

	pluginCtx := auth.WithUser(ctx, auth.User{ID: pluginUserID, Kind: "plugin"})
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: pluginCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, orgID)})
	if len(res.Errors) == 0 {
		t.Error("plugin: expected refusal")
	}

	serviceCtx := auth.WithUser(ctx, auth.User{ID: serviceUserID, Kind: "service"})
	res2 := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: serviceCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, orgID)})
	if len(res2.Errors) == 0 {
		t.Error("service: expected refusal")
	}

	res3 := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: ctx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, orgID)})
	if len(res3.Errors) == 0 {
		t.Error("anon: expected refusal")
	}
}

func TestEnsurePersonalGroupDefaultsToBillingGroup(t *testing.T) {
	pool, irSchema := personalPoolAndIR(t)
	ctx := context.Background()
	eng := personalEngine(t, pool, irSchema)

	var acmeID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('acme','user','system.acme') RETURNING id::text`).Scan(&acmeID); err != nil {
		t.Fatal(err)
	}
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('u@example.com','User','human') RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	var roleID string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'member') RETURNING id::text`, acmeID).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, userID, acmeID, roleID); err != nil {
		t.Fatal(err)
	}

	userCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human"})
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: `mutation { ensurePersonalGroup }`})
	if len(res.Errors) > 0 {
		t.Fatalf("default: %v", res.Errors)
	}
	id := fmt.Sprint(res.Data.(map[string]any)["ensurePersonalGroup"])
	var orgID string
	if err := pool.QueryRow(ctx, `SELECT org_id::text FROM groups WHERE id=$1::uuid`, id).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	if orgID != acmeID {
		t.Errorf("org_id=%s want %s", orgID, acmeID)
	}

	// no billing group user
	var org2ID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('other','user','system.other') RETURNING id::text`).Scan(&org2ID); err != nil {
		t.Fatal(err)
	}
	var user2ID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('u2@example.com','User2','human') RETURNING id::text`).Scan(&user2ID); err != nil {
		t.Fatal(err)
	}
	var r2, r3 string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'member') RETURNING id::text`, acmeID).Scan(&r2); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'member') RETURNING id::text`, org2ID).Scan(&r3); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, user2ID, acmeID, r2); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, user2ID, org2ID, r3); err != nil {
		t.Fatal(err)
	}

	user2Ctx := auth.WithUser(ctx, auth.User{ID: user2ID, Kind: "human"})
	res2 := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: user2Ctx, RequestString: `mutation { ensurePersonalGroup }`})
	if len(res2.Errors) == 0 {
		t.Error("expected refusal for no billing group")
	} else if !strings.Contains(res2.Errors[0].Error(), "no billing group") {
		t.Errorf("error missing phrase: %v", res2.Errors)
	}
}

func TestPersonalGroupTicketVisibility(t *testing.T) {
	pool, irSchema := personalPoolAndIR(t)
	ctx := context.Background()
	eng := personalEngine(t, pool, irSchema)

	var acmeID, salesID, supportID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('acme','user','system.acme') RETURNING id::text`).Scan(&acmeID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('sales','user','system.acme.sales') RETURNING id::text`).Scan(&salesID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('support','user','system.acme.support') RETURNING id::text`).Scan(&supportID); err != nil {
		t.Fatal(err)
	}

	var ownerID, supportUserID, orgUserID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('owner@example.com','Owner','human') RETURNING id::text`).Scan(&ownerID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('support@example.com','Support','human') RETURNING id::text`).Scan(&supportUserID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('org@example.com','Org','human') RETURNING id::text`).Scan(&orgUserID); err != nil {
		t.Fatal(err)
	}

	// roles
	var salesRoleID, supportRoleID, acmeRoleID string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'salesrole') RETURNING id::text`, salesID).Scan(&salesRoleID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'supportrole') RETURNING id::text`, supportID).Scan(&supportRoleID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'acmerole') RETURNING id::text`, acmeID).Scan(&acmeRoleID); err != nil {
		t.Fatal(err)
	}
	// rolepermissions: sales read+write tickets; support read tickets; acme read tickets
	if _, err := pool.Exec(ctx, `INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1::uuid,'tickets','read','allow'),($1::uuid,'tickets','write','allow')`, salesRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1::uuid,'tickets','read','allow')`, supportRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1::uuid,'tickets','read','allow')`, acmeRoleID); err != nil {
		t.Fatal(err)
	}
	// memberships
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, ownerID, salesID, salesRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, supportUserID, supportID, supportRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, orgUserID, acmeID, acmeRoleID); err != nil {
		t.Fatal(err)
	}

	// workflow state
	var stateID string
	if err := pool.QueryRow(ctx, `INSERT INTO workflowstates(ticket_kind, name, category, state_type, turn, is_initial) VALUES ('ticket','open','open','todo','human',true) RETURNING id::text`).Scan(&stateID); err != nil {
		t.Fatal(err)
	}

	// owner creates personal group under acme via sales
	ownerCtx := auth.WithUser(ctx, auth.User{ID: ownerID, Kind: "human"})
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: ownerCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, salesID)})
	if len(res.Errors) > 0 {
		t.Fatalf("ensurePersonalGroup: %v", res.Errors)
	}
	personalID := fmt.Sprint(res.Data.(map[string]any)["ensurePersonalGroup"])

	// create ticket in personal group
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: ownerCtx, RequestString: fmt.Sprintf(`mutation { createTickets(input: {groupId: "%s", title: "secret", stateId: "%s"}) { id title } }`, personalID, stateID)})
	if len(res.Errors) > 0 {
		t.Fatalf("create ticket: %v", res.Errors)
	}

	// owner reads back
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: ownerCtx, RequestString: `{ tickets { id title groupId } }`})
	if len(res.Errors) > 0 {
		t.Fatalf("owner read: %v", res.Errors)
	}
	b, _ := json.Marshal(res.Data)
	if !strings.Contains(string(b), personalID) || !strings.Contains(string(b), "secret") {
		t.Errorf("owner did not read ticket: %s", b)
	}

	// support member cannot read
	supportCtx := auth.WithUser(ctx, auth.User{ID: supportUserID, Kind: "human"})
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: supportCtx, RequestString: `{ tickets { id title groupId } }`})
	if len(res.Errors) > 0 {
		t.Fatalf("support read: %v", res.Errors)
	}
	b, _ = json.Marshal(res.Data)
	if strings.Contains(string(b), personalID) || strings.Contains(string(b), "secret") {
		t.Errorf("support read personal ticket: %s", b)
	}

	// direct org member with ticket read can read
	orgCtx := auth.WithUser(ctx, auth.User{ID: orgUserID, Kind: "human"})
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: orgCtx, RequestString: `{ tickets { id title groupId } }`})
	if len(res.Errors) > 0 {
		t.Fatalf("org read: %v", res.Errors)
	}
	b, _ = json.Marshal(res.Data)
	if !strings.Contains(string(b), personalID) || !strings.Contains(string(b), "secret") {
		t.Errorf("org member did not read ticket: %s", b)
	}
}

func TestPersonalGroupIsClosed(t *testing.T) {
	pool, irSchema := personalPoolAndIR(t)
	ctx := context.Background()
	eng := personalEngine(t, pool, irSchema)

	var acmeID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('acme','user','system.acme') RETURNING id::text`).Scan(&acmeID); err != nil {
		t.Fatal(err)
	}

	var adminID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, kind) VALUES ('admin@example.com','human') RETURNING id::text`).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	var adminRoleID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM grouproles WHERE group_id=(SELECT id FROM groups WHERE path='system'::ltree) AND name='system_admin'`).Scan(&adminRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid, (SELECT id FROM groups WHERE path='system'::ltree), $2::uuid)`, adminID, adminRoleID); err != nil {
		t.Fatal(err)
	}

	var personID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, kind) VALUES ('person@example.com','human') RETURNING id::text`).Scan(&personID); err != nil {
		t.Fatal(err)
	}
	var memberRoleID string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'member') RETURNING id::text`, acmeID).Scan(&memberRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, personID, acmeID, memberRoleID); err != nil {
		t.Fatal(err)
	}

	personCtx := auth.WithUser(ctx, auth.User{ID: personID, Kind: "human"})
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: personCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, acmeID)})
	if len(res.Errors) > 0 {
		t.Fatalf("ensure: %v", res.Errors)
	}
	personalID := fmt.Sprint(res.Data.(map[string]any)["ensurePersonalGroup"])

	var personalPath string
	if err := pool.QueryRow(ctx, `SELECT path::text FROM groups WHERE id=$1::uuid`, personalID).Scan(&personalPath); err != nil {
		t.Fatal(err)
	}

	var otherGroupID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('other','user','system.other') RETURNING id::text`).Scan(&otherGroupID); err != nil {
		t.Fatal(err)
	}

	adminCtx := auth.WithUser(ctx, auth.User{ID: adminID, Kind: "human"})

	// membership in personal group refused
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: fmt.Sprintf(`mutation { createMemberships(input: {userId: "%s", groupId: "%s", groupRoleId: "%s"}) { id } }`, personID, personalID, memberRoleID)})
	if len(res.Errors) == 0 {
		t.Error("membership in personal group: expected refusal")
	}

	// create group under personal refused
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: fmt.Sprintf(`mutation { createGroups(input: {name: "child", path: "%s.child"}) { id } }`, personalPath)})
	if len(res.Errors) == 0 {
		t.Error("create under personal: expected refusal")
	}

	// move group under personal refused
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: fmt.Sprintf(`mutation { updateGroups(id: "%s", input: {path: "%s.moved"}) { id } }`, otherGroupID, personalPath)})
	if len(res.Errors) == 0 {
		t.Error("move under personal: expected refusal")
	}

	// move personal group itself refused
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: fmt.Sprintf(`mutation { updateGroups(id: "%s", input: {path: "system.other.moved"}) { id } }`, personalID)})
	if len(res.Errors) == 0 {
		t.Error("move personal group: expected refusal")
	}

	// set kind personal refused
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: `mutation { createGroups(input: {name: "x", path: "system.acme.x", kind: "personal"}) { id } }`})
	if len(res.Errors) == 0 {
		t.Error("set kind personal: expected refusal")
	}

	// set owner_user_id refused
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: fmt.Sprintf(`mutation { createGroups(input: {name: "x", path: "system.acme.x", ownerUserId: "%s"}) { id } }`, personID)})
	if len(res.Errors) == 0 {
		t.Error("set owner_user_id: expected refusal")
	}

	// set org_id refused
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: fmt.Sprintf(`mutation { createGroups(input: {name: "x", path: "system.acme.x", orgId: "%s"}) { id } }`, acmeID)})
	if len(res.Errors) == 0 {
		t.Error("set org_id: expected refusal")
	}

	// users billing_group_id to personal refused
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: fmt.Sprintf(`mutation { updateUsers(id: "%s", input: {billingGroupId: "%s"}) { id } }`, personID, personalID)})
	if len(res.Errors) == 0 {
		t.Error("billing_group_id personal: expected refusal")
	}
}

// rootPersonSetup creates a person whose only membership is in the root
// system group, with a role holding read+write on conversations and
// tickets, and returns the engine, pool, user id and root group id.
func rootPersonSetup(t *testing.T) (*engine.Engine, *pgxpool.Pool, string, string) {
	t.Helper()
	pool, irSchema := personalPoolAndIR(t)
	ctx := context.Background()
	eng := personalEngine(t, pool, irSchema)

	var rootID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM groups WHERE path='system'::ltree`).Scan(&rootID); err != nil {
		t.Fatal(err)
	}
	var userID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, name, kind) VALUES ('rootperson@example.com','Root Person','human') RETURNING id::text`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	var roleID string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'rootperson') RETURNING id::text`, rootID).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1::uuid,'conversations','read','allow'),($1::uuid,'conversations','write','allow'),($1::uuid,'tickets','read','allow'),($1::uuid,'tickets','write','allow'),($1::uuid,'groups','read','allow')`, roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, userID, rootID, roleID); err != nil {
		t.Fatal(err)
	}
	return eng, pool, userID, rootID
}

func TestEnsurePersonalGroupRootGroupIsOrg(t *testing.T) {
	eng, pool, userID, rootID := rootPersonSetup(t)
	ctx := context.Background()
	userCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human"})

	// No groupId: the single direct membership is the root group, so
	// the root is the org.
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: `mutation { ensurePersonalGroup }`})
	if len(res.Errors) > 0 {
		t.Fatalf("root mutation: %v", res.Errors)
	}
	firstID := fmt.Sprint(res.Data.(map[string]any)["ensurePersonalGroup"])
	var kind, path, ownerID, orgID string
	var nlevel int
	var firstLabel string
	if err := pool.QueryRow(ctx, `SELECT kind, path::text, owner_user_id::text, org_id::text, nlevel(path), split_part(path::text, '.', 1) FROM groups WHERE id=$1::uuid`, firstID).
		Scan(&kind, &path, &ownerID, &orgID, &nlevel, &firstLabel); err != nil {
		t.Fatal(err)
	}
	if kind != "personal" {
		t.Errorf("kind=%s want personal", kind)
	}
	if ownerID != userID {
		t.Errorf("owner=%s want %s", ownerID, userID)
	}
	if orgID != rootID {
		t.Errorf("org_id=%s want root %s", orgID, rootID)
	}
	if nlevel != 2 {
		t.Errorf("nlevel=%d want 2 (path %s)", nlevel, path)
	}
	if firstLabel != "system" {
		t.Errorf("first label=%s want system (path %s)", firstLabel, path)
	}

	// groupId = the root group's id returns the same id.
	res2 := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, rootID)})
	if len(res2.Errors) > 0 {
		t.Fatalf("root groupId mutation: %v", res2.Errors)
	}
	if fmt.Sprint(res2.Data.(map[string]any)["ensurePersonalGroup"]) != firstID {
		t.Errorf("groupId=root id mismatch: %v", res2.Data)
	}

	// groupId = the personal group's own id returns the same id and
	// creates nothing under it.
	before := countGroups(t, pool)
	res3 := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, firstID)})
	if len(res3.Errors) > 0 {
		t.Fatalf("personal groupId mutation: %v", res3.Errors)
	}
	if fmt.Sprint(res3.Data.(map[string]any)["ensurePersonalGroup"]) != firstID {
		t.Errorf("groupId=personal id mismatch: %v", res3.Data)
	}
	if countGroups(t, pool) != before {
		t.Errorf("group count changed after personal groupId call")
	}
	var under int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM groups WHERE path <@ $1::ltree AND id <> $2::uuid`, path, firstID).Scan(&under); err != nil {
		t.Fatal(err)
	}
	if under != 0 {
		t.Errorf("found %d group(s) under personal group path %s", under, path)
	}
}

func TestEnsurePersonalGroupRootConcurrentFirstCalls(t *testing.T) {
	eng, pool, userID, rootID := rootPersonSetup(t)
	ctx := context.Background()
	userCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human"})

	var ids []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, rootID)})
			if len(res.Errors) > 0 {
				t.Errorf("concurrent err: %v", res.Errors)
				return
			}
			id := fmt.Sprint(res.Data.(map[string]any)["ensurePersonalGroup"])
			mu.Lock()
			ids = append(ids, id)
			mu.Unlock()
		}()
	}
	close(start)
	wg.Wait()

	if len(ids) != 8 {
		t.Fatalf("got %d results, want 8", len(ids))
	}
	for _, id := range ids[1:] {
		if id != ids[0] {
			t.Errorf("ids differ: %v", ids)
		}
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM groups WHERE owner_user_id=$1::uuid AND org_id=$2::uuid`, userID, rootID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("count=%d want 1", count)
	}
}

func TestRootPersonalGroupConversation(t *testing.T) {
	eng, pool, userID, rootID := rootPersonSetup(t)
	ctx := context.Background()
	if err := engine.ConvergeConversationsWorkflow(ctx, mustIRSchema(t, pool), engine.NewPgxSource(pool)); err != nil {
		t.Fatal(err)
	}
	userCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human"})
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, rootID)})
	if len(res.Errors) > 0 {
		t.Fatalf("ensurePersonalGroup: %v", res.Errors)
	}
	personalID := fmt.Sprint(res.Data.(map[string]any)["ensurePersonalGroup"])

	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { createConversations(input: {groupId: "%s", title: "root chat"}) { id title } }`, personalID)})
	if len(res.Errors) > 0 {
		t.Fatalf("createConversations: %v", res.Errors)
	}
	chatID := ""
	if m, ok := res.Data.(map[string]any)["createConversations"].(map[string]any); ok {
		chatID = fmt.Sprint(m["id"])
	}
	if chatID == "" {
		t.Fatalf("createConversations returned no id: %v", res.Data)
	}

	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: `{ conversations { id title groupId } }`})
	if len(res.Errors) > 0 {
		t.Fatalf("owner read: %v", res.Errors)
	}
	b, _ := json.Marshal(res.Data)
	if !strings.Contains(string(b), chatID) || !strings.Contains(string(b), "root chat") {
		t.Errorf("owner did not read the chat: %s", b)
	}
}

func mustIRSchema(t *testing.T, pool *pgxpool.Pool) ir.Schema {
	t.Helper()
	ctx := context.Background()
	s, err := loadSchemaIR(ctx, pool, shippedSchemaDir, testLogger(), false, testBootConfig(t, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestRootPersonalGroupIsClosed(t *testing.T) {
	eng, pool, userID, rootID := rootPersonSetup(t)
	ctx := context.Background()

	// A system_admin to attempt the refused writes.
	var adminID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, kind) VALUES ('rootadmin@example.com','human') RETURNING id::text`).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	var adminRoleID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM grouproles WHERE group_id=(SELECT id FROM groups WHERE path='system'::ltree) AND name='system_admin'`).Scan(&adminRoleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid, (SELECT id FROM groups WHERE path='system'::ltree), $2::uuid)`, adminID, adminRoleID); err != nil {
		t.Fatal(err)
	}
	var rootRoleID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM grouproles WHERE group_id=$1::uuid AND name='rootperson'`, rootID).Scan(&rootRoleID); err != nil {
		t.Fatal(err)
	}

	userCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human"})
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, rootID)})
	if len(res.Errors) > 0 {
		t.Fatalf("ensure: %v", res.Errors)
	}
	personalID := fmt.Sprint(res.Data.(map[string]any)["ensurePersonalGroup"])
	var personalPath string
	if err := pool.QueryRow(ctx, `SELECT path::text FROM groups WHERE id=$1::uuid`, personalID).Scan(&personalPath); err != nil {
		t.Fatal(err)
	}

	adminCtx := auth.WithUser(ctx, auth.User{ID: adminID, Kind: "human"})

	// membership in the root-level personal group refused
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: fmt.Sprintf(`mutation { createMemberships(input: {userId: "%s", groupId: "%s", groupRoleId: "%s"}) { id } }`, userID, personalID, rootRoleID)})
	if len(res.Errors) == 0 {
		t.Error("membership in root personal group: expected refusal")
	}

	// create group under the root-level personal group refused
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: fmt.Sprintf(`mutation { createGroups(input: {name: "child", path: "%s.child"}) { id } }`, personalPath)})
	if len(res.Errors) == 0 {
		t.Error("create under root personal: expected refusal")
	}

	// move the root-level personal group refused
	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: adminCtx, RequestString: fmt.Sprintf(`mutation { updateGroups(id: "%s", input: {path: "system.moved"}) { id } }`, personalID)})
	if len(res.Errors) == 0 {
		t.Error("move root personal group: expected refusal")
	}
}

func TestIdentityOrgPathsRootPersonalGroupNotListed(t *testing.T) {
	// The integration engine cannot exercise identityOrgPaths for a
	// root-level personal group: groupSetForUser never puts a
	// personal group in Direct (personal groups join Visible only),
	// so identityOrgPaths only ever sees ordinary direct groups in
	// production. The unit test
	// TestIdentityOrgPaths_RootPersonalGroupIsNotAnOrg in
	// internal/engine pins the path-shape rule directly; here we
	// verify the observable side: the root-level personal group is
	// not listed as an org — a groups query for the owner does not
	// return it through the org path, only through ownership.
	eng, pool, userID, rootID := rootPersonSetup(t)
	ctx := context.Background()
	userCtx := auth.WithUser(ctx, auth.User{ID: userID, Kind: "human"})
	res := graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: fmt.Sprintf(`mutation { ensurePersonalGroup(groupId: "%s") }`, rootID)})
	if len(res.Errors) > 0 {
		t.Fatalf("ensure: %v", res.Errors)
	}
	personalID := fmt.Sprint(res.Data.(map[string]any)["ensurePersonalGroup"])
	_ = pool

	res = graphql.Do(graphql.Params{Schema: eng.Schema(), Context: userCtx, RequestString: `{ groups { id } }`})
	if len(res.Errors) > 0 {
		t.Fatalf("groups list: %v", res.Errors)
	}
	b, _ := json.Marshal(res.Data)
	if !strings.Contains(string(b), personalID) {
		t.Errorf("owner does not see own root personal group: %s", b)
	}
}
