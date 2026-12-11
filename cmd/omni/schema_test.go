package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/schemaops"
)

// TestSchemaServer_RejectsUnauthorized: the admin gate runs before the
// DDL pool is touched, so a nil pool is safe and missing/bad tokens are 401.
func TestSchemaServer_RejectsUnauthorized(t *testing.T) {
	ss := &schemaServer{gate: adminGate{}}
	for _, tc := range []struct{ name, auth string }{
		{"missing", ""},
		{"wrong-token", "Bearer nope"},
		{"no-bearer-prefix", "secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/schema/apply", strings.NewReader(`{"dsl":"x"}`))
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			w := httptest.NewRecorder()
			ss.handleApply(w, r)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("got %d, want 401", w.Code)
			}
		})
	}
}

func TestSchemaServer_RejectsNonPost(t *testing.T) {
	ss := &schemaServer{gate: adminGate{}}
	w := httptest.NewRecorder()
	ss.handlePlan(w, httptest.NewRequest(http.MethodGet, "/schema/plan", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("got %d, want 405", w.Code)
	}
}

// TestCurrentSchemaDSL_RejectsNonGet: the method guard runs before the pool is
// touched, so a nil pool is safe and a POST is 405.
func TestCurrentSchemaDSL_RejectsNonGet(t *testing.T) {
	w := httptest.NewRecorder()
	currentSchemaDSLHandler(nil).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/schema/dsl", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("got %d, want 405", w.Code)
	}
}

func TestSchemaEndpointsEnabled(t *testing.T) {
	on := serverConfigFrom(map[string]string{})
	off := serverConfigFrom(map[string]string{"SCHEMA_ENDPOINTS": "off"})
	if !schemaEndpointsEnabled(on) {
		t.Error("SCHEMA_ENDPOINTS on → enabled")
	}
	if schemaEndpointsEnabled(off) {
		t.Error("SCHEMA_ENDPOINTS=off (ini) → disabled")
	}
}

// gateDDL is the schema of the tables the operator gate reads.
var gateDDL = []string{
	`CREATE EXTENSION IF NOT EXISTS ltree`,
	`CREATE TABLE users(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), email text NOT NULL, kind text NOT NULL DEFAULT 'human')`,
	`CREATE TABLE groups(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), path ltree NOT NULL, kind text DEFAULT 'user', owner_user_id uuid, org_id uuid)`,
	`CREATE TABLE grouproles(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_id uuid NOT NULL, name text NOT NULL)`,
	`CREATE TABLE memberships(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid NOT NULL, group_id uuid NOT NULL, group_role_id uuid NOT NULL)`,
}

// gateTestPool returns a scratch database carrying the tables the operator
// gate reads, holding only the seeded system_admin op@example.com. Skips
// without a live Postgres, like fallbackTestPool.
func gateTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	pool := sharedScratchDB(t, "omni_gate_test", gateDDL)
	var gid, rid, uid string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(path) VALUES ('system') RETURNING id::text`).Scan(&gid); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO grouproles(group_id, name) VALUES ($1::uuid, 'system_admin') RETURNING id::text`, gid).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, kind) VALUES ('op@example.com', 'human') RETURNING id::text`).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1::uuid, $2::uuid, $3::uuid)`, uid, gid, rid); err != nil {
		t.Fatal(err)
	}
	return pool
}

// TestAdminGateAdmitsSystemAdmin: a bare "Bearer " header and an arbitrary
// bearer authorise nothing, while a system_admin user's own credential
// passes the gate. There is no token to configure anymore.
func TestAdminGateAdmitsSystemAdmin(t *testing.T) {
	pool := gateTestPool(t)
	if _, err := pool.Exec(context.Background(), `INSERT INTO users(email, kind) VALUES ('plain@example.com', 'human')`); err != nil {
		t.Fatal(err)
	}
	authenticator := auth.NewAuthenticator(nil, nil, func(ctx context.Context, key string) (auth.User, error) {
		var email string
		switch key {
		case "op-key":
			email = "op@example.com"
		case "plain-key":
			email = "plain@example.com"
		default:
			return auth.User{}, errors.New("auth: no such key")
		}
		var uid string
		if err := pool.QueryRow(ctx, `SELECT id::text FROM users WHERE email = $1`, email).Scan(&uid); err != nil {
			return auth.User{}, err
		}
		return auth.User{ID: uid, Kind: "human"}, nil
	})
	gate := &adminGate{auth: authenticator, pool: pool}
	bearer := func(h string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/schema/apply", nil)
		if h != "" {
			r.Header.Set("Authorization", h)
		}
		return r
	}
	for _, h := range []string{"", "Bearer ", "Bearer bogus"} {
		if gate.allowed(bearer(h)) {
			t.Errorf("header %q must refuse", h)
		}
	}
	if !gate.allowed(bearer("Bearer op-key")) {
		t.Error("a system_admin user's credential must pass the gate")
	}
	if gate.allowed(bearer("Bearer plain-key")) {
		t.Error("a signed-in user without the role must not pass the gate")
	}
}

// TestSchemaServer_UnknownBearer401OnPlan: a token-shaped bearer matching
// no user is refused with 401 on /schema/plan — the same unknown-credential
// refusal the auth middleware answers on /query. The body names what would
// work instead of the removed operator token.
func TestSchemaServer_UnknownBearer401OnPlan(t *testing.T) {
	ss := &schemaServer{
		gate: adminGate{},
		authenticate: func(ctx context.Context, token string) (auth.User, error) {
			return auth.User{}, errors.New("auth: unrecognised API key")
		},
		loadFragments: func(ctx context.Context) ([]schemaops.Fragment, error) { return nil, nil },
		groupByHandle: func(ctx context.Context, h string) (string, bool, error) { return "", false, nil },
	}
	r := httptest.NewRequest(http.MethodPost, "/schema/plan",
		strings.NewReader(`{"dsl":"table A { id uuid pk }","fragment":"core-a"}`))
	r.Header.Set("Authorization", "Bearer stale-token-value")
	w := httptest.NewRecorder()
	ss.handlePlan(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401", w.Code)
	}
	if !strings.Contains(w.Body.String(), "not authorised for schema changes") {
		t.Errorf("body %q must name the credential that would work", w.Body.String())
	}
}

// TestAuthorizeSchemaRequest_OperatorPath: a system_admin admitted by the
// gate plans as an operator without touching the group path.
func TestAuthorizeSchemaRequest_OperatorPath(t *testing.T) {
	ss := &schemaServer{
		gate:          adminGate{allow: func(r *http.Request) bool { return true }},
		loadFragments: func(ctx context.Context) ([]schemaops.Fragment, error) { return nil, nil },
	}
	r := httptest.NewRequest(http.MethodPost, "/schema/plan",
		strings.NewReader(`{"dsl":"table A { id uuid pk }","fragment":"core-a"}`))
	r.Header.Set("Authorization", "Bearer op-key")
	caller, code, msg := ss.authorizeSchemaRequest(context.Background(), r, "core-a")
	if code != 0 || !caller.isOperator {
		t.Fatalf("operator = %d %q %+v, want the operator path", code, msg, caller)
	}
}

// groupTestServer returns a schemaServer whose group-gate seams are stubbed:
// authenticate resolves the fixed user, groupPath maps "G" to system.acme
// (and anything else to system.<lower>), and authorizeSchema grants exactly
// the paths in allow.
func groupTestServer(user auth.User, allow map[string]bool, role string) *schemaServer {
	return &schemaServer{
		authenticate: func(ctx context.Context, token string) (auth.User, error) {
			return user, nil
		},
		groupByHandle: func(ctx context.Context, h string) (string, bool, error) { return "", false, nil },
		groupPath: func(ctx context.Context, groupID string) (string, error) {
			if groupID == "G" {
				return "system.acme", nil
			}
			return "system." + strings.ToLower(groupID), nil
		},
		authorizeSchema: func(ctx context.Context, userID, targetPath string) (bool, error) {
			return allow[targetPath], nil
		},
		authorizingRole: func(ctx context.Context, userID, targetPath string) (string, error) {
			return role, nil
		},
	}
}

// withGroupFragments records group-owned fragments on the server so the gate
// resolves ownership from the owner columns. Each entry is "handle:groupID".
func withGroupFragments(ss *schemaServer, entries ...string) *schemaServer {
	var frags []schemaops.Fragment
	for _, e := range entries {
		handle, gid, _ := strings.Cut(e, ":")
		frags = append(frags, schemaops.Fragment{Name: handle, OwnerKind: "group", OwnerID: gid})
	}
	ss.loadFragments = func(ctx context.Context) ([]schemaops.Fragment, error) { return frags, nil }
	return ss
}

func groupRequest(fragment string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/schema/plan",
		strings.NewReader(`{"dsl":"table acme_X { id uuid pk }","fragment":"`+fragment+`"}`))
	r.Header.Set("Authorization", "Bearer user-key")
	return r
}

// TestAuthorizeGroupFragment_Allowed: a user with schema/write in G may plan
// and apply acme — the gate answers the fragment's own group path, with
// the deepest authorising role attached for the grant converge.
func TestAuthorizeGroupFragment_Allowed(t *testing.T) {
	ss := withGroupFragments(groupTestServer(auth.User{ID: "u-alice"}, map[string]bool{"system.acme": true}, "role-acme"), "acme:G")
	caller, code, msg := ss.authorizeSchemaRequest(context.Background(), groupRequest("acme"), "acme")
	if code != 0 {
		t.Fatalf("refused acme: %d %s", code, msg)
	}
	if caller.isOperator {
		t.Error("group caller reported as operator")
	}
	if caller.userID != "u-alice" || caller.groupID != "G" || caller.roleID != "role-acme" || caller.targetPath != "system.acme" {
		t.Errorf("caller = %+v, want alice/G/role-acme/system.acme", caller)
	}
}

// TestAuthorizeGroupFragment_RefusedElsewhere: the same user is refused on
// core and on beta — the third path is scoped to the owned fragment.
func TestAuthorizeGroupFragment_RefusedElsewhere(t *testing.T) {
	ss := withGroupFragments(groupTestServer(auth.User{ID: "u-alice"}, map[string]bool{"system.acme": true}, "role-acme"), "acme:G", "beta:H")
	if _, code, _ := ss.authorizeSchemaRequest(context.Background(), groupRequest("core"), "core"); code != http.StatusUnauthorized {
		t.Errorf("core with a user key = %d, want 401", code)
	}
	r := groupRequest("beta")
	caller, code, _ := ss.authorizeSchemaRequest(context.Background(), r, "beta")
	if code != http.StatusForbidden {
		t.Errorf("beta = %d (%+v), want 403", code, caller)
	}
}

// TestAuthorizeGroupFragment_ParentGrant: a grant held in G's parent reaches
// the child path — the gate authorises against the fragment's own group path,
// so ancestor grants apply exactly like the permission engine's subtree rule.
func TestAuthorizeGroupFragment_ParentGrant(t *testing.T) {
	ss := withGroupFragments(&schemaServer{
		authenticate: func(ctx context.Context, token string) (auth.User, error) {
			return auth.User{ID: "u-bob"}, nil
		},
		groupByHandle: func(ctx context.Context, h string) (string, bool, error) { return "", false, nil },
		groupPath: func(ctx context.Context, groupID string) (string, error) {
			return "system.acme.team", nil // fragment's own group, a child of the grant
		},
		authorizeSchema: func(ctx context.Context, userID, targetPath string) (bool, error) {
			if targetPath != "system.acme.team" {
				t.Errorf("authorised at %q, want the fragment's own group path", targetPath)
			}
			return true, nil // the engine/SQL maps the parent grant onto this path
		},
		authorizingRole: func(ctx context.Context, userID, targetPath string) (string, error) {
			return "role-parent", nil
		},
	}, "team:team")
	caller, code, msg := ss.authorizeSchemaRequest(context.Background(), groupRequest("team"), "team")
	if code != 0 {
		t.Fatalf("parent grant refused: %d %s", code, msg)
	}
	if caller.roleID != "role-parent" || caller.targetPath != "system.acme.team" {
		t.Errorf("caller = %+v, want parent role at the child path", caller)
	}
}

// TestGroupAllowDestructiveRefused: a group caller's allowDestructive is
// refused before the DDL pool is touched (nil pool is safe).
func TestGroupAllowDestructiveRefused(t *testing.T) {
	ss := withGroupFragments(groupTestServer(auth.User{ID: "u-alice"}, map[string]bool{"system.acme": true}, "role-acme"), "acme:G")
	r := httptest.NewRequest(http.MethodPost, "/schema/apply",
		strings.NewReader(`{"dsl":"table acme_X { id uuid pk }","fragment":"acme","allowDestructive":true}`))
	r.Header.Set("Authorization", "Bearer user-key")
	w := httptest.NewRecorder()
	ss.handleApply(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("code = %d, want 403", w.Code)
	}
	if !strings.Contains(w.Body.String(), "allowDestructive") || !strings.Contains(w.Body.String(), "operator-only") {
		t.Errorf("body %q must name the flag as operator-only", w.Body.String())
	}
}

// TestValidateGroupFragment_Rules: the apply-time check names the block and
// the rule for each failing shape, and passes a @scoped table referencing
// core and its own fragment.
func TestValidateGroupFragment_Rules(t *testing.T) {
	core := "table Groups {\n  id uuid pk\n  path ltree\n}\n\ntable Users {\n  id uuid pk\n}\n"
	mk := func(gdsl string) ([]schemaops.Fragment, error) {
		frags := []schemaops.Fragment{{Name: "core-a", DSL: core}, {Name: "acme", OwnerKind: "group", OwnerID: "G", DSL: gdsl}}
		merged, err := schemaops.Parse(schemaops.MergeSchemaFragments(frags))
		if err != nil {
			return nil, err
		}
		return frags, validateGroupFragment("acme", frags, merged)
	}
	if _, err := mk("table acme_Orders {\n  id uuid pk\n  group_id uuid ->Groups.id\n  owner_id uuid ->Users.id\n  @scoped\n}\n"); err != nil {
		t.Errorf("scoped table referencing core refused: %v", err)
	}
	for _, tc := range []struct{ name, dsl, want string }{
		{"ticket", "ticket Requests {\n  component text\n}\ntable Tickets {\n  id uuid pk\n  group_id uuid ->Groups.id\n  title text\n  @scoped\n}\n", "rule 1"},
		{"unscoped", "table acme_Orders {\n  id uuid pk\n}\n", "rule 2"},
	} {
		_, err := mk(tc.dsl)
		if err == nil {
			t.Errorf("%s accepted, want refusal", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q must name %s", tc.name, err, tc.want)
		}
	}
}

// TestApplyAuditDetail_NamesFragmentAndUser: the schema.apply line gains the
// fragment name, and for a group fragment the acting user instead of the
// remote address alone.
func TestApplyAuditDetail_NamesFragmentAndUser(t *testing.T) {
	msg, actor := applyAuditDetail("core", schemaCaller{isOperator: true}, "applied 1 steps (destructive=false)")
	if !strings.Contains(msg, "fragment=core") {
		t.Errorf("operator audit %q missing fragment", msg)
	}
	if actor != "" {
		t.Errorf("operator audit carries user %q", actor)
	}
	msg, actor = applyAuditDetail("acme", schemaCaller{userID: "u-alice"}, "applied 1 steps (destructive=false)")
	if !strings.Contains(msg, "fragment=acme") || !strings.Contains(msg, "u-alice") {
		t.Errorf("group audit %q must name fragment and user", msg)
	}
	if actor != "u-alice" {
		t.Errorf("group audit actor = %q, want u-alice", actor)
	}
}

// TestGrantGroupFragmentTables_ConvergesRole: a successful apply grants the
// four actions on declared tables to the applying role and revokes them for
// tables the fragment no longer declares — and touches nothing else.
func TestGrantGroupFragmentTables_ConvergesRole(t *testing.T) {
	db := &recordingDB{}
	oldDSL := "table Orders {\n  id uuid pk\n}\n\ntable Legacy {\n  id uuid pk\n}\n"
	newDSL := "table Orders {\n  id uuid pk\n  note text\n}\n\ntable Lines {\n  id uuid pk\n}\n"
	grantGroupFragmentTables(context.Background(), db, nil, "role-acme", oldDSL, newDSL)
	granted := map[string]bool{}
	revoked := ""
	for i, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO rolepermissions") {
			granted[db.args[i][1].(string)+"/"+db.args[i][2].(string)] = true
		}
		if strings.Contains(st, "DELETE FROM rolepermissions") {
			revoked = strings.Join(db.args[i][1].([]string), ",")
		}
	}
	for _, want := range []string{
		"orders/read", "orders/write", "orders/delete", "orders/subscribe",
		"lines/read", "lines/write", "lines/delete", "lines/subscribe",
	} {
		if !granted[want] {
			t.Errorf("no grant on %q: %v", want, granted)
		}
	}
	if !strings.Contains(revoked, "legacy") {
		t.Errorf("revoke list %q missing the dropped table", revoked)
	}
	if strings.Contains(revoked, "orders") || strings.Contains(revoked, "lines") {
		t.Errorf("revoke list %q touches live tables", revoked)
	}
	bumped := false
	for _, st := range db.stmts {
		if strings.Contains(st, "UPDATE users SET permission_version") {
			bumped = true
		}
	}
	if !bumped {
		t.Error("role members were not version-bumped")
	}
}

// TestHandleFragments_CanAlter: the listing marks canAlter per caller —
// operators everywhere, a group caller exactly on their fragment.
func TestHandleFragments_CanAlter(t *testing.T) {
	frags := []schemaops.Fragment{
		{Name: "core-a", DSL: "table A {\n  id uuid pk\n}\n"},
		{Name: "mci", DSL: "table B {\n  id uuid pk\n}\n"},
		{Name: "acme", OwnerKind: "group", OwnerID: "G", DSL: "table C {\n  id uuid pk\n  group_id uuid ->Groups.id\n  @scoped\n}\n"},
		{Name: "beta", OwnerKind: "group", OwnerID: "H", DSL: "table D {\n  id uuid pk\n  group_id uuid ->Groups.id\n  @scoped\n}\n"},
	}
	newListing := func(user auth.User) *schemaServer {
		return &schemaServer{
			systemAdmin:   func(ctx context.Context, id string) bool { return false },
			loadFragments: func(ctx context.Context) ([]schemaops.Fragment, error) { return frags, nil },
			groupPath: func(ctx context.Context, gid string) (string, error) {
				return "system." + strings.ToLower(gid), nil
			},
			authorizeSchema: func(ctx context.Context, id, path string) (bool, error) {
				return path == "system.g", nil
			},
		}
	}
	check := func(user auth.User, want map[string]bool) {
		t.Helper()
		ss := newListing(user)
		r := httptest.NewRequest(http.MethodGet, "/schema/fragments", nil)
		r = r.WithContext(auth.WithUser(r.Context(), user))
		w := httptest.NewRecorder()
		ss.handleFragments(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("code = %d, body = %s", w.Code, w.Body.String())
		}
		var got []schemaFragmentInfo
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode listing: %v", err)
		}
		byName := map[string]schemaFragmentInfo{}
		for _, info := range got {
			byName[info.Name] = info
		}
		for name, can := range want {
			info, ok := byName[name]
			if !ok {
				t.Fatalf("fragment %q missing in %s", name, w.Body.String())
			}
			if info.CanAlter != can {
				t.Errorf("fragment %q canAlter = %v, want %v", name, info.CanAlter, can)
			}
		}
		// Group rows carry their owner; core rows carry none.
		if byName["acme"].GroupID == nil || *byName["acme"].GroupID != "G" {
			t.Errorf("group row missing groupId: %+v", byName["acme"])
		}
		if byName["core-a"].GroupID != nil {
			t.Errorf("core row carries groupId: %+v", byName["core-a"])
		}
		// Kinds classify correctly.
		if byName["core-a"].Kind != "core" || byName["mci"].Kind != "plugin" || byName["acme"].Kind != "group" {
			t.Errorf("kinds wrong: %+v", byName)
		}
	}
	check(auth.User{ID: "u-alice"}, map[string]bool{"core-a": false, "mci": false, "acme": true, "beta": false})
	// A caller with no user identity is refused, not listed as an operator.
	anon := newListing(auth.User{})
	ar := httptest.NewRequest(http.MethodGet, "/schema/fragments", nil)
	ar = ar.WithContext(auth.WithUser(ar.Context(), auth.User{}))
	aw := httptest.NewRecorder()
	anon.handleFragments(aw, ar)
	if aw.Code != http.StatusUnauthorized {
		t.Errorf("identity-less listing = %d, want 401", aw.Code)
	}
	op := newListing(auth.User{ID: "u-op"})
	op.systemAdmin = func(ctx context.Context, id string) bool { return true }
	r := httptest.NewRequest(http.MethodGet, "/schema/fragments", nil)
	r = r.WithContext(auth.WithUser(r.Context(), auth.User{ID: "u-op"}))
	w := httptest.NewRecorder()
	op.handleFragments(w, r)
	if !strings.Contains(w.Body.String(), `"canAlter":true`) {
		t.Errorf("system_admin cannot alter: %s", w.Body.String())
	}
}

// handleServer is a group-gate server where group G holds the handle acme
// and group N has none; no fragment is recorded yet.
func handleServer(allow map[string]bool) *schemaServer {
	ss := groupTestServer(auth.User{ID: "u-alice"}, allow, "role-acme")
	ss.loadFragments = func(ctx context.Context) ([]schemaops.Fragment, error) { return nil, nil }
	ss.groupByHandle = func(ctx context.Context, h string) (string, bool, error) {
		if h == "acme" {
			return "G", true, nil
		}
		return "", false, nil
	}
	ss.groupHandle = func(ctx context.Context, gid string) (string, bool, error) {
		switch gid {
		case "G":
			return "acme", true, nil
		case "N":
			return "", true, nil
		}
		return "", false, nil
	}
	return ss
}

// TestAuthorizeGroupFragment_FirstApplyResolvesByHandle: a fragment with no
// row yet is resolved through Groups.handle, so the first apply is gated by
// the group that holds the handle.
func TestAuthorizeGroupFragment_FirstApplyResolvesByHandle(t *testing.T) {
	ss := handleServer(map[string]bool{"system.acme": true})
	caller, code, msg := ss.authorizeSchemaRequest(context.Background(), groupRequest("acme"), "acme")
	if code != 0 || caller.groupID != "G" || caller.roleID != "role-acme" {
		t.Fatalf("first apply = %d %q %+v, want the group G caller", code, msg, caller)
	}
	// A handle nobody holds is not a group fragment: operator-only.
	if _, code, _ := ss.authorizeSchemaRequest(context.Background(), groupRequest("nobody"), "nobody"); code != http.StatusUnauthorized {
		t.Errorf("unheld handle = %d, want 401", code)
	}
	// A user without the grant is refused on the handle's group.
	deny := handleServer(map[string]bool{})
	if _, code, _ := deny.authorizeSchemaRequest(context.Background(), groupRequest("acme"), "acme"); code != http.StatusForbidden {
		t.Errorf("ungranted = %d, want 403", code)
	}
}

// TestAuthorizeGroupFragment_UUIDNameRefused: group:<uuid> is refused with a
// message that fragments are named by handle; a group with no handle is told
// the column to set.
func TestAuthorizeGroupFragment_UUIDNameRefused(t *testing.T) {
	ss := handleServer(map[string]bool{"system.acme": true, "system.n": true})
	_, code, msg := ss.authorizeSchemaRequest(context.Background(), groupRequest("group:G"), "group:G")
	if code != http.StatusBadRequest || !strings.Contains(msg, "named by handle") || !strings.Contains(msg, `"acme"`) {
		t.Errorf("group:G = %d %q, want a named-by-handle refusal naming acme", code, msg)
	}
	_, code, msg = ss.authorizeSchemaRequest(context.Background(), groupRequest("group:N"), "group:N")
	if code != http.StatusBadRequest || !strings.Contains(msg, "has no handle") || !strings.Contains(msg, "Groups.handle") {
		t.Errorf("group:N = %d %q, want a refusal naming Groups.handle", code, msg)
	}
	// Without a grant the refusal does not leak the group's handle.
	deny := handleServer(map[string]bool{})
	_, code, msg = deny.authorizeSchemaRequest(context.Background(), groupRequest("group:G"), "group:G")
	if code != http.StatusForbidden || strings.Contains(msg, "acme") {
		t.Errorf("ungranted group:G = %d %q, want 403 without the handle", code, msg)
	}
}

// TestOwnerOf: a recorded fragment reports its columns; a new name resolves
// through the handle, and otherwise reads as a plugin.
func TestOwnerOf(t *testing.T) {
	ss := handleServer(nil)
	frags := []schemaops.Fragment{{Name: "core-a", OwnerKind: "core"}, {Name: "beta", OwnerKind: "group", OwnerID: "H"}}
	for name, want := range map[string][2]string{
		"core-a": {"core", ""}, "beta": {"group", "H"}, "acme": {"group", "G"}, "mci": {"plugin", "mci"},
	} {
		kind, id := ss.ownerOf(context.Background(), frags, name)
		if kind != want[0] || id != want[1] {
			t.Errorf("%s = %s/%s, want %s/%s", name, kind, id, want[0], want[1])
		}
	}
}

// TestHandleFragments_ReportsOwner: the listing carries owner, and groupId
// as a transitional copy of owner.id for group fragments only.
func TestHandleFragments_ReportsOwner(t *testing.T) {
	ss := &schemaServer{
		systemAdmin: func(ctx context.Context, id string) bool { return true },
		loadFragments: func(ctx context.Context) ([]schemaops.Fragment, error) {
			return []schemaops.Fragment{
				{Name: "core-a", DSL: "x", OwnerKind: "core"},
				{Name: "mci", DSL: "x", OwnerKind: "plugin", OwnerID: "mci"},
				{Name: "acme", DSL: "x", OwnerKind: "group", OwnerID: "G"},
			}, nil
		},
	}
	r := httptest.NewRequest(http.MethodGet, "/schema/fragments", nil)
	r = r.WithContext(auth.WithUser(r.Context(), auth.User{ID: "u-root"}))
	w := httptest.NewRecorder()
	ss.handleFragments(w, r)
	var out []struct {
		Name    string `json:"name"`
		Kind    string `json:"kind"`
		GroupID string `json:"groupId"`
		Owner   struct{ Kind, ID string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out) != 3 {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	for _, f := range out {
		switch f.Name {
		case "core-a":
			if f.Owner.Kind != "core" || f.Owner.ID != "" || f.GroupID != "" {
				t.Errorf("core row = %+v", f)
			}
		case "mci":
			if f.Owner.Kind != "plugin" || f.Owner.ID != "mci" || f.GroupID != "" {
				t.Errorf("plugin row = %+v", f)
			}
		case "acme":
			if f.Kind != "group" || f.Owner.ID != "G" || f.GroupID != "G" {
				t.Errorf("group row = %+v", f)
			}
		}
	}
}

// TestDesiredDSL_FirstApplyCreatesRowWithOwner: the first apply to a handle
// with no fragment yet yields a fragment carrying the group's owner columns,
// while an existing fragment keeps its own.
func TestDesiredDSL_FirstApplyCreatesRowWithOwner(t *testing.T) {
	ss := handleServer(nil)
	ss.loadFragments = func(ctx context.Context) ([]schemaops.Fragment, error) {
		return []schemaops.Fragment{{Name: "core-a", DSL: "table A {\n  id uuid pk\n}\n", OwnerKind: "core"}}, nil
	}
	_, next, err := ss.desiredDSL(context.Background(), schemaRequest{DSL: "table acme_Notes {\n  id uuid pk\n}\n", Fragment: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	var got *schemaops.Fragment
	for i := range next {
		if next[i].Name == "acme" {
			got = &next[i]
		}
	}
	if got == nil || got.OwnerKind != "group" || got.OwnerID != "G" {
		t.Fatalf("new fragment = %+v, want group/G", got)
	}
	for _, f := range next {
		if f.Name == "core-a" && f.OwnerKind != "core" {
			t.Errorf("core lost its owner: %+v", f)
		}
	}
}

// TestDesiredDSL_LegacyGroupFragmentMovesToHandle is the legacy tenant's
// recovery: its fragment predates handles (still named group:G, owner
// columns set by the reconcile) and the group has since set its first
// handle, acme. An apply to acme moves that fragment to the handle (one
// fragment for the group, owner kept) and passes the group rules, instead
// of giving the group a second fragment beside the legacy one.
func TestDesiredDSL_LegacyGroupFragmentMovesToHandle(t *testing.T) {
	const core = "table Groups {\n  id uuid pk\n  path ltree\n}\n"
	const body = " {\n  id uuid pk\n  group_id uuid ->Groups.id\n  @scoped\n}\n"
	ss := handleServer(map[string]bool{"system.acme": true})
	recorded := []schemaops.Fragment{
		{Name: "core-a", DSL: core, OwnerKind: "core"},
		{Name: "group:G", DSL: "table Notes" + body, OwnerKind: "group", OwnerID: "G"},
	}
	ss.loadFragments = func(ctx context.Context) ([]schemaops.Fragment, error) { return recorded, nil }

	caller, code, msg := ss.authorizeSchemaRequest(context.Background(), groupRequest("acme"), "acme")
	if code != 0 || caller.groupID != "G" {
		t.Fatalf("authorize acme = %d %q %+v, want the group G caller", code, msg, caller)
	}
	desired, next, err := ss.desiredDSL(context.Background(), schemaRequest{DSL: "table acme_Notes" + body, Fragment: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	if len(next) != 2 {
		t.Fatalf("next = %+v, want core-a and acme only", next)
	}
	for _, f := range next {
		switch f.Name {
		case "core-a":
		case "acme":
			if f.OwnerKind != "group" || f.OwnerID != "G" || !strings.Contains(f.DSL, "acme_Notes") {
				t.Errorf("acme = %+v, want group/G holding acme_Notes", f)
			}
		default:
			t.Errorf("unexpected fragment %q (the legacy row must move, not stay)", f.Name)
		}
	}
	merged, err := schemaops.Parse([]byte(desired))
	if err != nil {
		t.Fatal(err)
	}
	if err := validateGroupFragment("acme", next, merged); err != nil {
		t.Errorf("recovered apply refused: %v", err)
	}
	if recorded[1].Name != "group:G" {
		t.Errorf("the recorded set was modified: %+v", recorded)
	}
}

// TestValidateGroupFragment_Rule5 names the block and the required shape for
// an unprefixed group table and accepts the prefixed one.
func TestValidateGroupFragment_Rule5(t *testing.T) {
	core := "table Groups {\n  id uuid pk\n  path ltree\n}\n"
	check := func(dsl string) error {
		frags := []schemaops.Fragment{{Name: "core-a", OwnerKind: "core", DSL: core}, {Name: "acme", OwnerKind: "group", OwnerID: "G", DSL: dsl}}
		merged, err := schemaops.Parse(schemaops.MergeSchemaFragments(frags))
		if err != nil {
			t.Fatal(err)
		}
		return validateGroupFragment("acme", frags, merged)
	}
	const body = " {\n  id uuid pk\n  group_id uuid ->Groups.id\n  @scoped\n}\n"
	err := check("table Notes" + body)
	if err == nil || !strings.Contains(err.Error(), `block "Notes" in fragment "acme"`) || !strings.Contains(err.Error(), "acme_Notes") || !strings.Contains(err.Error(), "(rule 5)") {
		t.Errorf("unprefixed = %v", err)
	}
	if err := check("table acme_Notes" + body); err != nil {
		t.Errorf("prefixed refused: %v", err)
	}
	if err := check("table acme_Meeting_Notes" + body); err == nil {
		t.Error("underscore in the table part accepted")
	}
}

// TestValidatePluginPrefix: a non-packaged plugin fragment is refused
// without the prefix, a packaged one is accepted without; core is exempt.
func TestValidatePluginPrefix(t *testing.T) {
	ss := &schemaServer{pluginPackaged: func(ctx context.Context, name string) (bool, error) { return name == "git", nil }}
	next := func(name, dsl string) []schemaops.Fragment {
		return []schemaops.Fragment{
			{Name: "core-a", OwnerKind: "core", DSL: "table Plain {\n  id uuid pk\n}\n"},
			{Name: name, OwnerKind: "plugin", OwnerID: name, DSL: dsl},
		}
	}
	plain := "table Widgets {\n  id uuid pk\n}\n"
	if err := ss.validatePluginPrefix(context.Background(), "gadgets", next("gadgets", plain)); err == nil || !strings.Contains(err.Error(), "gadgets_Widgets") {
		t.Errorf("non-packaged plugin without prefix = %v", err)
	}
	if err := ss.validatePluginPrefix(context.Background(), "gadgets", next("gadgets", "table gadgets_Widgets {\n  id uuid pk\n}\n")); err != nil {
		t.Errorf("non-packaged plugin with prefix refused: %v", err)
	}
	if err := ss.validatePluginPrefix(context.Background(), "git", next("git", plain)); err != nil {
		t.Errorf("packaged plugin refused: %v", err)
	}
	if err := ss.validatePluginPrefix(context.Background(), "core-a", next("gadgets", plain)); err != nil {
		t.Errorf("core refused: %v", err)
	}
	if err := ss.validatePluginPrefix(context.Background(), "", next("gadgets", plain)); err != nil {
		t.Errorf("whole-schema submission checked: %v", err)
	}
}

// TestValidateFragmentName: a first apply creating a plugin fragment under a
// reserved name (a core table, a group's handle) is refused naming the
// reserver; the owning plugin's own name, a recorded fragment, a group
// fragment named for its handle, a core fragment and a whole-schema
// submission pass.
func TestValidateFragmentName(t *testing.T) {
	ss := handleServer(nil)
	recorded := []schemaops.Fragment{
		{Name: "core-a", OwnerKind: "core", DSL: "table Users {\n  id uuid pk\n}\n"},
		{Name: "mci", OwnerKind: "plugin", OwnerID: "mci", DSL: "table Plugins {\n  id uuid pk\n}\n"},
	}
	ss.loadFragments = func(ctx context.Context) ([]schemaops.Fragment, error) { return recorded, nil }
	ss.nameHolders = func(ctx context.Context) ([]string, []string, error) {
		return []string{"git", "gadgets", "mci"}, []string{"acme", "beta"}, nil
	}
	nextWith := func(name string) []schemaops.Fragment {
		_, next, err := ss.desiredDSL(context.Background(), schemaRequest{DSL: "table " + name + "_Things {\n  id uuid pk\n}\n", Fragment: name})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return next
	}
	// handleServer resolves only acme to a group, so a new fragment named
	// beta reads as plugin beta's and meets the handle beta holds.
	for name, by := range map[string]string{"users": "core table Users", "beta": "group handle beta"} {
		err := ss.validateFragmentName(context.Background(), name, nextWith(name))
		if err == nil || !strings.Contains(err.Error(), by) || !strings.Contains(err.Error(), "fragment name") {
			t.Errorf("%s: err = %v, want a fragment-name refusal naming %q", name, err, by)
		}
	}
	for _, name := range []string{"gadgets", "git", "mci", "acme", "core-b"} {
		if err := ss.validateFragmentName(context.Background(), name, nextWith(name)); err != nil {
			t.Errorf("%q refused: %v", name, err)
		}
	}
	if err := ss.validateFragmentName(context.Background(), "", nil); err != nil {
		t.Errorf("whole-schema submission checked: %v", err)
	}
}

// TestPluginNameReserved: a new plugin name may not be a core table, a
// group's handle, a fragment someone else owns or the core family; a
// fragment the plugin itself owns is not a collision.
func TestPluginNameReserved(t *testing.T) {
	frags := []schemaops.Fragment{
		{Name: "core-auth", OwnerKind: "core", DSL: "table Users {\n  id uuid pk\n}\n"},
		{Name: "mci", OwnerKind: "plugin", OwnerID: "mci", DSL: "table Plugins2 {\n  id uuid pk\n}\n"},
		{Name: "acme", OwnerKind: "group", OwnerID: "G", DSL: "table acme_Notes {\n  id uuid pk\n}\n"},
		{Name: "gadgets", OwnerKind: "plugin", OwnerID: "gadgets", DSL: "table gadgets_Widgets {\n  id uuid pk\n}\n"},
	}
	for name, by := range map[string]string{
		"users": "core table Users", "beta": "group handle beta", "acme": "fragment acme",
		"core": "core fragment core-auth",
	} {
		err := pluginNameReserved(name, frags, []string{"git"}, []string{"acme", "beta"})
		if err == nil || !strings.Contains(err.Error(), by) || !strings.Contains(err.Error(), "plugin name") {
			t.Errorf("%s: err = %v, want a plugin-name refusal naming %q", name, err, by)
		}
	}
	// gadgets' and mci's fragments are their own (applied before a first
	// registration landed, or a re-registration after a row was deleted).
	for _, name := range []string{"gadgets", "mci", "search"} {
		if err := pluginNameReserved(name, frags, []string{"git"}, []string{"acme"}); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
}

// TestNotifyFragmentApplied_PluginFragmentOnly: the re-check seam fires
// exactly once for a plugin-owned fragment, and never for an empty
// fragment name, a group-owned fragment, or a nil seam.
func TestNotifyFragmentApplied_PluginFragmentOnly(t *testing.T) {
	pluginFrags := []schemaops.Fragment{{Name: "mci", OwnerKind: "plugin", OwnerID: "mci"}}
	groupFrags := []schemaops.Fragment{{Name: "acme", OwnerKind: "group", OwnerID: "G"}}

	var got []string
	ss := &schemaServer{pluginFragmentApplied: func(_ context.Context, p string) { got = append(got, p) }}
	ss.notifyFragmentApplied(context.Background(), "mci", pluginFrags)
	if len(got) != 1 || got[0] != "mci" {
		t.Errorf("plugin fragment notified %v, want one call with mci", got)
	}
	ss.notifyFragmentApplied(context.Background(), "", pluginFrags)
	if len(got) != 1 {
		t.Errorf("empty fragment name notified: %v", got)
	}
	ss.notifyFragmentApplied(context.Background(), "acme", groupFrags)
	if len(got) != 1 {
		t.Errorf("group-owned fragment notified: %v", got)
	}
	// A nil seam never panics.
	(&schemaServer{}).notifyFragmentApplied(context.Background(), "mci", pluginFrags)
}

// TestSchemaApply_RechecksPluginStatus pins the missing wiring this plan
// closes: apply re-checks the plugin row, and main hands it the store.
// apply itself needs a live DDL pool, so the pin reads the source it
// ships, in the style of the audit coverage test.
func TestSchemaApply_RechecksPluginStatus(t *testing.T) {
	body := funcBody(t, "schema.go", "func (s *schemaServer) apply")
	if !strings.Contains(body, "s.notifyFragmentApplied(") {
		t.Error("apply never re-checks the plugin row: no s.notifyFragmentApplied( call in its body")
	}
	raw, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	if !strings.Contains(string(raw), "pluginFragmentApplied: registrations.FragmentApplied") {
		t.Error("main.go does not wire pluginFragmentApplied: registrations.FragmentApplied into the schemaServer")
	}
}
