package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
)

var addPeopleDDL = []string{
	`CREATE EXTENSION IF NOT EXISTS ltree`,
	`CREATE TABLE users(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text NOT NULL, kind text NOT NULL DEFAULT 'human', name text, disabled bool NOT NULL DEFAULT false)`,
	`CREATE TABLE groups(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), name text NOT NULL, kind text DEFAULT 'user', path ltree NOT NULL, owner_user_id uuid)`,
	`CREATE TABLE grouproles(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_id uuid NOT NULL REFERENCES groups(id), name text NOT NULL, template text, origin uuid)`,
	`CREATE TABLE memberships(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid NOT NULL REFERENCES users(id), group_id uuid NOT NULL REFERENCES groups(id), group_role_id uuid NOT NULL REFERENCES grouproles(id))`,
	`CREATE TABLE signuprules(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_id uuid REFERENCES groups(id), domain text NOT NULL, effect text NOT NULL, role_id uuid REFERENCES grouproles(id), UNIQUE(group_id, domain, effect))`,
	`CREATE TABLE auditevents(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), actor_id text, actor_kind text, actor_name text, action text, resource_type text, resource_id text, group_id uuid, before jsonb, after jsonb, result text, message text, source text, request_ip text, origin text)`,
}

func addPeoplePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return sharedScratchDB(t, "omni_addpeople_test", addPeopleDDL)
}

func addPeopleSetup(t *testing.T, pool *pgxpool.Pool) (groupID, roleID, otherRoleID, otherGroupID, rootGroupID string) {
	t.Helper()
	ctx := context.Background()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustQuery := func(q string, args ...any) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, q, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	rootGroupID = mustQuery(`INSERT INTO groups(name, kind, path) VALUES ('system','system','system') RETURNING id::text`)
	groupID = mustQuery(`INSERT INTO groups(name, kind, path) VALUES ('Acme','user','acme') RETURNING id::text`)
	otherGroupID = mustQuery(`INSERT INTO groups(name, kind, path) VALUES ('Other','user','other') RETURNING id::text`)
	roleID = mustQuery(`INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'editor') RETURNING id::text`, groupID)
	otherRoleID = mustQuery(`INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'editor') RETURNING id::text`, otherGroupID)
	_ = otherRoleID
	_ = mustQuery(`INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'viewer') RETURNING id::text`, groupID)
	mustExec(`INSERT INTO users(email, kind, name) VALUES ('admin@example.com','human','Admin')`)
	mustExec(`INSERT INTO users(email, kind, name) VALUES ('member@example.com','human','Member')`)
	mustExec(`INSERT INTO users(email, kind, name) VALUES ('fresh@example.com','human','Fresh')`)
	mustExec(`INSERT INTO users(email, kind, name) VALUES ('svc@example.com','service','Svc')`)
	mustExec(`INSERT INTO users(email, kind, name) VALUES ('plug@example.com','plugin','Plug')`)
	mustExec(`INSERT INTO users(email, kind, name, disabled) VALUES ('disabled@example.com','human','Disabled', true)`)
	return groupID, roleID, otherRoleID, otherGroupID, rootGroupID
}

// allowAll authorizes every request; membershipsOnly denies signuprules.
func addPeopleAuthz(denySignup bool) func(ctx context.Context, userID, resource, action, targetPath string) (bool, error) {
	return func(ctx context.Context, userID, resource, action, targetPath string) (bool, error) {
		if denySignup && resource == "signuprules" {
			return false, nil
		}
		return true, nil
	}
}

func callAddPeople(t *testing.T, pool *pgxpool.Pool, authorize func(ctx context.Context, userID, resource, action, targetPath string) (bool, error), body string) (int, addPeopleResponse, string) {
	t.Helper()
	h := addPeopleHandler(pool, authorize, pool)
	req := httptest.NewRequest(http.MethodPost, "/access/add-people", strings.NewReader(body))
	req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: "caller", Kind: "human"}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var resp addPeopleResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	return rec.Code, resp, rec.Body.String()
}

func TestAddPeopleKinds(t *testing.T) {
	pool := addPeoplePool(t)
	groupID, roleID, _, _, _ := addPeopleSetup(t, pool)
	ctx := context.Background()
	// member already holds the role; a second role in the group for the
	// replace case is set up separately in its test.
	var memberID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM users WHERE email='member@example.com'`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, memberID, groupID, roleID); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["fresh@example.com","member@example.com","new@example.com","@example.com","svc@example.com"]}`, groupID, roleID)
	code, resp, raw := callAddPeople(t, pool, addPeopleAuthz(false), body)
	if code != 200 {
		t.Fatalf("code %d body %s", code, raw)
	}
	if !resp.Written || len(resp.Steps) != 5 {
		t.Fatalf("resp %+v", resp)
	}
	wantKinds := []string{"membership", "already_member", "invite", "domain_rule", "blocked"}
	for i, k := range wantKinds {
		if resp.Steps[i].Kind != k {
			t.Errorf("step %d kind %q want %q", i, resp.Steps[i].Kind, k)
		}
		if _, present := resp.Steps[i].Entry, false; present {
			_ = present
		}
	}
	if resp.Steps[4].Reason != "cannot_add" {
		t.Errorf("service step reason %q want cannot_add", resp.Steps[4].Reason)
	}
	if strings.Contains(raw, "not_a_person") || strings.Contains(raw, `"name"`) {
		t.Errorf("response leaks name or not_a_person: %s", raw)
	}
	// Real writes: one membership for fresh, two signup rules.
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM memberships WHERE group_id=$1::uuid`, groupID).Scan(&n); err != nil || n != 2 {
		t.Errorf("memberships = %d err %v want 2", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM signuprules WHERE group_id=$1::uuid`, groupID).Scan(&n); err != nil || n != 2 {
		t.Errorf("signuprules = %d err %v want 2", n, err)
	}
}

func TestAddPeoplePluginAccountBlocked(t *testing.T) {
	pool := addPeoplePool(t)
	groupID, roleID, _, _, _ := addPeopleSetup(t, pool)
	code, resp, raw := callAddPeople(t, pool, addPeopleAuthz(false), fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["plug@example.com"]}`, groupID, roleID))
	if code != 200 || len(resp.Steps) != 1 || resp.Steps[0].Kind != "blocked" || resp.Steps[0].Reason != "cannot_add" {
		t.Fatalf("code %d resp %+v raw %s", code, resp, raw)
	}
	if strings.Contains(raw, "not_a_person") {
		t.Errorf("answer contains not_a_person: %s", raw)
	}
}

func TestAddPeopleAccountWithNoMembership(t *testing.T) {
	pool := addPeoplePool(t)
	groupID, roleID, _, _, _ := addPeopleSetup(t, pool)
	body := fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["fresh@example.com"]}`, groupID, roleID)
	code, resp, raw := callAddPeople(t, pool, addPeopleAuthz(false), body)
	if code != 200 || len(resp.Steps) != 1 || resp.Steps[0].Kind != "membership" {
		t.Fatalf("code %d resp %+v raw %s", code, resp, raw)
	}
	var m, s int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM memberships`).Scan(&m); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM signuprules`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	if m != 1 || s != 0 {
		t.Errorf("memberships %d signuprules %d want 1/0", m, s)
	}
}

func TestAddPeopleReplaceRole(t *testing.T) {
	pool := addPeoplePool(t)
	groupID, roleID, _, _, _ := addPeopleSetup(t, pool)
	ctx := context.Background()
	var viewerID string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM grouproles WHERE group_id=$1::uuid AND name='viewer'`, groupID).Scan(&viewerID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO signuprules(group_id, domain, effect, role_id) VALUES ($1::uuid,'rep@example.com','allow',$2::uuid)`, groupID, viewerID); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["rep@example.com"]}`, groupID, roleID)
	code, resp, raw := callAddPeople(t, pool, addPeopleAuthz(false), body)
	if code != 200 || len(resp.Steps) != 1 || resp.Steps[0].Kind != "invite" || resp.Steps[0].ReplacesRole != "viewer" {
		t.Fatalf("code %d resp %+v raw %s", code, resp, raw)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM signuprules WHERE group_id=$1::uuid AND domain='rep@example.com'`, groupID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rules %d err %v want 1", n, err)
	}
	var gotRole string
	if err := pool.QueryRow(ctx, `SELECT role_id::text FROM signuprules WHERE group_id=$1::uuid AND domain='rep@example.com'`, groupID).Scan(&gotRole); err != nil || gotRole != roleID {
		t.Errorf("rule role %q err %v want %q", gotRole, err, roleID)
	}
	// Same role again: no write, kind stays invite, no replaces_role.
	code, resp, _ = callAddPeople(t, pool, addPeopleAuthz(false), body)
	if code != 200 || resp.Steps[0].ReplacesRole != "" {
		t.Errorf("second call resp %+v code %d", resp, code)
	}
}

func TestAddPeopleDenyRules(t *testing.T) {
	pool := addPeoplePool(t)
	groupID, roleID, _, _, _ := addPeopleSetup(t, pool)
	ctx := context.Background()
	// Ancestor deny: deny at acme? The group itself is acme; use a parent
	// by adding a parent group 'corp' above a child 'corp.acme'.
	var parentID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('Corp','user','corp') RETURNING id::text`).Scan(&parentID); err != nil {
		t.Fatal(err)
	}
	childID := ""
	if err := pool.QueryRow(ctx, `INSERT INTO groups(name, kind, path) VALUES ('CorpAcme','user','corp.acme') RETURNING id::text`).Scan(&childID); err != nil {
		t.Fatal(err)
	}
	childRole := ""
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid,'editor') RETURNING id::text`, childID).Scan(&childRole); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO signuprules(group_id, domain, effect) VALUES ($1::uuid,'example.com','deny')`, parentID); err != nil {
		t.Fatal(err)
	}
	// Global deny for a second domain.
	if _, err := pool.Exec(ctx, `INSERT INTO signuprules(domain, effect) VALUES ('globaldeny.com','deny')`); err != nil {
		t.Fatal(err)
	}
	_ = groupID
	_ = roleID
	code, resp, raw := callAddPeople(t, pool, addPeopleAuthz(false), fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["a@example.com","b@globaldeny.com"]}`, childID, childRole))
	if code != 200 {
		t.Fatalf("code %d raw %s", code, raw)
	}
	if len(resp.Steps) != 2 || resp.Steps[0].Kind != "blocked" || resp.Steps[0].Reason != "deny_rule" || resp.Steps[0].BlockedAtGroup != "Corp" {
		t.Errorf("ancestor deny step %+v", resp.Steps)
	}
	if resp.Steps[1].Kind != "blocked" || resp.Steps[1].Reason != "deny_rule" || resp.Steps[1].BlockedAtGroup != "" {
		t.Errorf("global deny step %+v", resp.Steps[1])
	}
}

func TestAddPeopleDryRunThenReal(t *testing.T) {
	pool := addPeoplePool(t)
	groupID, roleID, _, _, _ := addPeopleSetup(t, pool)
	body := fmt.Sprintf(`{"group_id":%q,"role_id":%q,"dry_run":true,"entries":["dry@example.com","@dry.com"]}`, groupID, roleID)
	code, dry, raw := callAddPeople(t, pool, addPeopleAuthz(false), body)
	if code != 200 || dry.Written {
		t.Fatalf("dry code %d %+v %s", code, dry, raw)
	}
	var m, s int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM memberships`).Scan(&m); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM signuprules`).Scan(&s); err != nil {
		t.Fatal(err)
	}
	if m != 0 || s != 0 {
		t.Fatalf("dry run wrote memberships %d signuprules %d", m, s)
	}
	real := strings.Replace(body, `"dry_run":true`, ``, 1)
	// Fix JSON after removing dry_run: the comma handling is simple here
	// because dry_run was followed by entries; rebuild explicitly.
	real = fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["dry@example.com","@dry.com"]}`, groupID, roleID)
	code, live, _ := callAddPeople(t, pool, addPeopleAuthz(false), real)
	if code != 200 || !live.Written {
		t.Fatalf("real code %d %+v", code, live)
	}
	if len(dry.Steps) != len(live.Steps) {
		t.Fatalf("step counts differ dry %v live %v", dry.Steps, live.Steps)
	}
	for i := range dry.Steps {
		if dry.Steps[i] != live.Steps[i] {
			t.Errorf("step %d dry %+v live %+v", i, dry.Steps[i], live.Steps[i])
		}
	}
}

func TestAddPeopleRollbackOnFailure(t *testing.T) {
	pool := addPeoplePool(t)
	groupID, roleID, _, _, _ := addPeopleSetup(t, pool)
	// Two identical invite entries plan two INSERTs of the same
	// (group_id, domain, effect) rule; the second violates the unique
	// constraint inside the transaction, so the whole call rolls back.
	code, _, raw := callAddPeople(t, pool, addPeopleAuthz(false), fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["dup@example.com","dup@example.com"]}`, groupID, roleID))
	if code == 200 {
		t.Fatalf("duplicate invite call unexpectedly succeeded: %s", raw)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM signuprules WHERE group_id=$1::uuid`, groupID).Scan(&n); err != nil || n != 0 {
		t.Errorf("rollback left %d signuprules err %v", n, err)
	}
}

func TestAddPeopleAuthorizationRefusals(t *testing.T) {
	pool := addPeoplePool(t)
	groupID, roleID, otherRoleID, _, _ := addPeopleSetup(t, pool)
	// Missing signuprules write -> 403.
	code, _, _ := callAddPeople(t, pool, addPeopleAuthz(true), fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["x@example.com"]}`, groupID, roleID))
	if code != http.StatusForbidden {
		t.Errorf("signuprules refusal code %d want 403", code)
	}
	// Role from another group -> refusal.
	code, _, _ = callAddPeople(t, pool, addPeopleAuthz(false), fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["x@example.com"]}`, groupID, otherRoleID))
	if code != http.StatusBadRequest && code != http.StatusForbidden {
		t.Errorf("role-in-other-group code %d", code)
	}
	// Exception role (origin set).
	ctx := context.Background()
	var excRole string
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name, origin) VALUES ($1::uuid,'exc', gen_random_uuid()) RETURNING id::text`, groupID).Scan(&excRole); err != nil {
		t.Fatal(err)
	}
	code, _, _ = callAddPeople(t, pool, addPeopleAuthz(false), fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["x@example.com"]}`, groupID, excRole))
	if code != http.StatusBadRequest && code != http.StatusForbidden {
		t.Errorf("exception role code %d", code)
	}
}

func TestAddPeopleDisabledHuman(t *testing.T) {
	pool := addPeoplePool(t)
	groupID, roleID, _, _, _ := addPeopleSetup(t, pool)
	code, resp, raw := callAddPeople(t, pool, addPeopleAuthz(false), fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["disabled@example.com"]}`, groupID, roleID))
	if code != 200 || len(resp.Steps) != 1 || resp.Steps[0].Kind != "membership" {
		t.Fatalf("code %d resp %+v raw %s", code, resp, raw)
	}
}

func TestAddPeopleNoUsersReadNeeded(t *testing.T) {
	// The handler looks users up by SQL, never through a permissioned
	// read: a caller with no read on users still gets the answer. The
	// authorize stub here only grants the two writes the endpoint
	// requires and would deny a read on users.
	pool := addPeoplePool(t)
	groupID, roleID, _, _, _ := addPeopleSetup(t, pool)
	var mid string
	if err := pool.QueryRow(context.Background(), `SELECT id::text FROM users WHERE email='member@example.com'`).Scan(&mid); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid,$2::uuid,$3::uuid)`, mid, groupID, roleID); err != nil {
		t.Fatal(err)
	}
	authorize := func(ctx context.Context, userID, resource, action, targetPath string) (bool, error) {
		return (resource == "memberships" || resource == "signuprules") && action == "write", nil
	}
	code, resp, raw := callAddPeople(t, pool, authorize, fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["member@example.com"]}`, groupID, roleID))
	if code != 200 || len(resp.Steps) != 1 || resp.Steps[0].Kind != "already_member" {
		t.Fatalf("code %d resp %+v raw %s", code, resp, raw)
	}
}

func TestAddPeopleInvalidEntry(t *testing.T) {
	pool := addPeoplePool(t)
	groupID, roleID, _, _, _ := addPeopleSetup(t, pool)
	code, _, raw := callAddPeople(t, pool, addPeopleAuthz(false), fmt.Sprintf(`{"group_id":%q,"role_id":%q,"entries":["not-an-email"]}`, groupID, roleID))
	if code != http.StatusBadRequest || !strings.Contains(raw, "not-an-email") {
		t.Errorf("invalid entry code %d raw %s", code, raw)
	}
}
