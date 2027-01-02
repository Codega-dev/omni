package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
	"example.com/omni/internal/pluginproto"
)

const (
	enableAcme   = "aaaaaaaa-0000-0000-0000-000000000001"
	enableGlobex = "aaaaaaaa-0000-0000-0000-000000000002"
)

func enableTestDB() *recordingDB {
	return &recordingDB{
		pluginRows: map[string]modulePluginRow{
			"accounting": {
				name:     "accounting",
				handlers: `["accounting.list","accounting.post"]`,
				roles: `[{"name":"accounting_user","grants":[
					{"resource":"invoices","action":"read"},
					{"resource":"invoices","action":"write"},
					{"resource":"handler:accounting.list","action":"invoke"},
					{"resource":"handler:accounting.post","action":"invoke"}]},
					{"name":"accounting_admin","grants":[
					{"resource":"invoices","action":"delete"},
					{"resource":"handler:accounting.*","action":"invoke"}]}]`,
			},
		},
		groups: map[string]bool{enableAcme: true, enableGlobex: true},
	}
}

// grantNames returns the resource/action pairs granted in the trace.
func grantNames(db *recordingDB) []string {
	var out []string
	for i, s := range db.stmts {
		if strings.Contains(s, "INSERT INTO rolepermissions") {
			out = append(out, db.args[i][1].(string)+"/"+db.args[i][2].(string))
		}
	}
	return out
}

// TestModuleEnable_CreatesRolesInGroupOnly pins instantiation: enabling
// accounting for Acme creates the template roles in Acme (tagged
// "<plugin>/<name>") with their rules, and touches no other group.
func TestModuleEnable_CreatesRolesInGroupOnly(t *testing.T) {
	db := enableTestDB()
	s := newPluginStore(db, slog.Default())

	roles, grants, err := s.instantiateRoles(context.Background(), "accounting", enableAcme)
	if err != nil {
		t.Fatalf("instantiateRoles: %v", err)
	}
	if roles != 2 {
		t.Errorf("roles = %d, want 2", roles)
	}
	for _, i := range grantNames(db) {
		_ = i
	}
	// Every grouproles row addressed targets Acme: the role lookup, the
	// insert, and the template sync all carry the group.
	for i, s := range db.stmts {
		switch {
		case strings.Contains(s, "FROM grouproles WHERE group_id"):
			if db.args[i][0].(string) != enableAcme {
				t.Errorf("role lookup aimed at %v, want Acme only", db.args[i][0])
			}
		case strings.Contains(s, "INTO grouproles"):
			if db.args[i][0].(string) != enableAcme {
				t.Errorf("grouproles write aimed at %v, want Acme only", db.args[i][0])
			}
		}
	}
	// Template tags carried on the rows (insert or sync path).
	joined := strings.Join(db.stmts, "\n")
	if !strings.Contains(joined, "grouproles") {
		t.Errorf("no grouproles write issued: %v", db.kinds())
	}
	var tags []string
	for i, s := range db.stmts {
		if strings.Contains(s, "INTO grouproles") {
			tags = append(tags, db.args[i][2].(string))
		} else if strings.Contains(s, "UPDATE grouproles SET template") {
			tags = append(tags, db.args[i][1].(string))
		}
	}
	for _, want := range []string{"accounting/accounting_user", "accounting/accounting_admin"} {
		found := false
		for _, tag := range tags {
			if tag == want {
				found = true
			}
		}
		if !found {
			t.Errorf("template tag %q not instantiated (tags=%v)", want, tags)
		}
	}
	// Wildcard expansion: accounting_admin's handler:accounting.* became
	// the announced handlers, and no bare wildcard row was written.
	names := grantNames(db)
	for _, want := range []string{
		"invoices/read", "invoices/write",
		"handler:accounting.list/invoke", "handler:accounting.post/invoke",
		"invoices/delete",
	} {
		found := false
		for _, n := range names {
			if n == want {
				found = true
			}
		}
		if !found {
			t.Errorf("grant %q missing (grants=%v)", want, names)
		}
	}
	for _, n := range names {
		if strings.Contains(n, "*") {
			t.Errorf("unexpanded wildcard grant written: %q", n)
		}
	}
	if grants != len(names) {
		t.Errorf("grants = %d, want %d written rows", grants, len(names))
	}
}

// TestModuleEnable_Idempotent pins re-enable: the same template syncs
// the same rows (rules reset and rewritten, memberships never touched).
func TestModuleEnable_Idempotent(t *testing.T) {
	db := enableTestDB()
	s := newPluginStore(db, slog.Default())

	if _, _, err := s.instantiateRoles(context.Background(), "accounting", enableAcme); err != nil {
		t.Fatalf("first enable: %v", err)
	}
	base := len(db.stmts)
	if _, _, err := s.instantiateRoles(context.Background(), "accounting", enableAcme); err != nil {
		t.Fatalf("second enable: %v", err)
	}
	kinds := db.kinds()[base:]
	has := func(w string) bool {
		for _, k := range kinds {
			if k == w {
				return true
			}
		}
		return false
	}
	if !has("rules-reset") || !has("grant") {
		t.Errorf("re-enable trace = %v, want rules-reset + grant (sync)", kinds)
	}
	for _, k := range kinds {
		if k == "ensure-membership" || k == "bump-version" {
			t.Errorf("re-enable touched memberships: %v", kinds)
		}
	}
}

// TestModuleEnable_ChangedTemplateSyncs pins re-sync: a changed template
// on re-enable adds and removes rules (the new set is what lands) and
// keeps memberships (no membership write anywhere in the trace).
func TestModuleEnable_ChangedTemplateSyncs(t *testing.T) {
	db := enableTestDB()
	s := newPluginStore(db, slog.Default())

	if _, _, err := s.instantiateRoles(context.Background(), "accounting", enableAcme); err != nil {
		t.Fatalf("first enable: %v", err)
	}
	db.pluginRows["accounting"] = modulePluginRow{
		name:     "accounting",
		handlers: `["accounting.list","accounting.post"]`,
		roles: `[{"name":"accounting_user","grants":[
			{"resource":"invoices","action":"read"},
			{"resource":"invoices","action":"approve"}]},
			{"name":"accounting_admin","grants":[
			{"resource":"invoices","action":"delete"},
			{"resource":"handler:accounting.*","action":"invoke"}]}]`,
	}
	base := len(db.stmts)
	if _, _, err := s.instantiateRoles(context.Background(), "accounting", enableAcme); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	names := map[string]bool{}
	for i, st := range db.stmts[base:] {
		if strings.Contains(st, "INSERT INTO rolepermissions") {
			names[db.args[base+i][1].(string)+"/"+db.args[base+i][2].(string)] = true
		}
	}
	if names["invoices/write"] {
		t.Errorf("removed rule invoices/write still granted: %v", names)
	}
	if !names["invoices/approve"] {
		t.Errorf("added rule invoices/approve missing: %v", names)
	}
	for _, k := range db.kinds()[base:] {
		if k == "ensure-membership" {
			t.Errorf("re-sync touched memberships")
		}
	}
}

// TestModuleEnable_GateRefused pins the write-scope gate: a caller
// without a grant reaching the group is refused before any SQL runs.
func TestModuleEnable_GateRefused(t *testing.T) {
	db := enableTestDB()
	store := newPluginStore(db, slog.Default())
	mod := &moduleGate{
		authorize: func(ctx context.Context, userID, resource, action, targetPath string) (bool, error) {
			return false, nil
		},
		groupPath: func(ctx context.Context, groupID string) (string, error) {
			return "system.acme", nil
		},
	}
	h := pluginEnableOrModuleHandler(testOperatorGate(t), store, nil, mod)
	body := `{"id":"accounting","group_id":"` + enableAcme + `"}`
	req := httptest.NewRequest(http.MethodPost, "/plugins/enable", strings.NewReader(body))
	req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: "u-alice", Kind: "human"}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("code = %d, want 403", w.Code)
	}
	if len(db.stmts) != 0 {
		t.Errorf("refused enable ran SQL: %v", db.kinds())
	}
}

// TestModuleEnable_GateAllowed pins the happy path through the
// combined handler: an Acme grant reaches Acme, instantiation runs,
// and the response reports the roles.
func TestModuleEnable_GateAllowed(t *testing.T) {
	db := enableTestDB()
	store := newPluginStore(db, slog.Default())
	mod := &moduleGate{
		authorize: func(ctx context.Context, userID, resource, action, targetPath string) (bool, error) {
			if resource != "grouproles" || action != "write" {
				t.Errorf("gate checked %s/%s, want grouproles/write", resource, action)
			}
			return targetPath == "system.acme", nil
		},
		groupPath: func(ctx context.Context, groupID string) (string, error) {
			return "system.acme", nil
		},
	}
	h := pluginEnableOrModuleHandler(&adminGate{}, store, nil, mod)
	body := `{"id":"accounting","group_id":"` + enableAcme + `"}`
	req := httptest.NewRequest(http.MethodPost, "/plugins/enable", strings.NewReader(body))
	req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: "u-alice", Kind: "human"}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, body = %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out["enabled"] != true {
		t.Fatalf("body = %s", w.Body.String())
	}
	if out["roles"] != float64(2) {
		t.Errorf("roles = %v, want 2", out["roles"])
	}
}

// TestModuleEnable_OperatorGoesThroughGate: an operator is checked against
// the module gate like anyone else — a refusal reaches them, not a bypass.
func TestModuleEnable_OperatorGoesThroughGate(t *testing.T) {
	db := enableTestDB()
	store := newPluginStore(db, slog.Default())
	mod := &moduleGate{
		authorize: func(ctx context.Context, userID, resource, action, targetPath string) (bool, error) {
			return false, nil
		},
		groupPath: func(ctx context.Context, groupID string) (string, error) {
			return "system.acme", nil
		},
	}
	h := pluginEnableOrModuleHandler(testOperatorGate(t), store, nil, mod)
	body := `{"id":"accounting","group_id":"` + enableAcme + `"}`
	req := httptest.NewRequest(http.MethodPost, "/plugins/enable", strings.NewReader(body))
	req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: "u-operator", Kind: "human"}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("code = %d, want 403", w.Code)
	}
	if len(db.stmts) != 0 {
		t.Errorf("refused enable ran SQL: %v", db.kinds())
	}
}

// TestModuleEnable_RootSystemAdminReachesDescendant: a system_admin in the
// root system group enables a module for a descendant group through the
// grant model — the bootstrap grouproles/write grant on the root role
// reaches the descendant path, so no bypass is needed. A stranger with no
// grants is still refused.
func TestModuleEnable_RootSystemAdminReachesDescendant(t *testing.T) {
	pool := gateTestPool(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `CREATE TABLE rolepermissions(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), group_role_id uuid NOT NULL, resource text NOT NULL, action text NOT NULL, effect text NOT NULL, conditions jsonb)`); err != nil {
		t.Fatal(err)
	}
	// The gate database is shared: leave it with gateDDL's tables only.
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), `DROP TABLE IF EXISTS rolepermissions`); err != nil {
			t.Errorf("drop rolepermissions: %v", err)
		}
	})
	var roleID, opID string
	if err := pool.QueryRow(ctx, `SELECT gr.id::text FROM grouproles gr JOIN groups g ON g.id = gr.group_id WHERE gr.name = 'system_admin' AND g.path = 'system'::ltree`).Scan(&roleID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1::uuid, 'grouproles', 'write', 'allow')`, roleID); err != nil {
		t.Fatal(err)
	}
	var acmeID string
	if err := pool.QueryRow(ctx, `INSERT INTO groups(path) VALUES ('system.acme') RETURNING id::text`).Scan(&acmeID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM users WHERE email = 'op@example.com'`).Scan(&opID); err != nil {
		t.Fatal(err)
	}
	mod := writeScopeGate(pool, permissions.New(resolvePermissions(pool)))
	allowed, path, err := mod.allowed(ctx, opID, acmeID)
	if err != nil {
		t.Fatal(err)
	}
	if !allowed || path != "system.acme" {
		t.Errorf("allowed = %v path = %q, want true/system.acme (root grant reaches the descendant)", allowed, path)
	}
	var strangerID string
	if err := pool.QueryRow(ctx, `INSERT INTO users(email, kind) VALUES ('stranger@example.com', 'human') RETURNING id::text`).Scan(&strangerID); err != nil {
		t.Fatal(err)
	}
	if allowed, _, err := mod.allowed(ctx, strangerID, acmeID); err != nil || allowed {
		t.Errorf("stranger allowed = %v err = %v, want false/nil", allowed, err)
	}
}

// TestExpandTemplateGrants_Wildcard pins the handler.* expansion
// against the announced set, including the bare-all form.
func TestExpandTemplateGrants_Wildcard(t *testing.T) {
	tmpl := pluginproto.RoleTemplate{Name: "admin", Grants: []pluginproto.Grant{
		{Resource: "handler:accounting.*", Action: "invoke"},
		{Resource: "invoices", Action: "read"},
	}}
	got := expandTemplateGrants(tmpl, []string{"accounting.list", "other.op"})
	names := map[string]bool{}
	for _, g := range got {
		names[g.Resource+"/"+g.Action] = true
	}
	if !names["handler:accounting.list/invoke"] || names["handler:other.op/invoke"] || !names["invoices/read"] {
		t.Errorf("expansion = %v", got)
	}
	all := expandTemplateGrants(pluginproto.RoleTemplate{Name: "x", Grants: []pluginproto.Grant{
		{Resource: "handler:*", Action: "invoke"},
	}}, []string{"a.b"})
	if len(all) != 1 || all[0].Resource != "handler:a.b" {
		t.Errorf("bare-all expansion = %+v", all)
	}
}

// TestExpandTemplateGrants_LeavesOutTheConfiguration: "everything the plugin does" in
// a group's role is not the plugin's configuration, which all groups share.
func TestExpandTemplateGrants_LeavesOutTheConfiguration(t *testing.T) {
	handlers := []string{"ledger.list", "ledger.config.describe", "ledger.config.set", "ledger.config.history", "ledger.logs.read"}
	expand := func(resources ...string) string {
		var tmpl pluginproto.RoleTemplate
		for _, r := range resources {
			tmpl.Grants = append(tmpl.Grants, pluginproto.Grant{Resource: r, Action: "invoke"})
		}
		var got []string
		for _, g := range expandTemplateGrants(tmpl, handlers) {
			got = append(got, g.Resource)
		}
		return strings.Join(got, " ")
	}
	const want = "handler:ledger.list handler:ledger.config.history"
	for _, wildcard := range []string{"handler:*", "handler:ledger.*"} {
		if got := expand(wildcard); got != want {
			t.Errorf("%s = %s, want %s", wildcard, got, want)
		}
	}
	if got := expand("handler:ledger.config.set"); got != "handler:ledger.config.set" {
		t.Errorf("a template that names it: %s", got)
	}
}
