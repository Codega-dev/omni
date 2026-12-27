//go:build integration

// Per-permission decisions on a plugin's manifest, run against a live
// Postgres (see authz_integration_test.go for the database).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
	"example.com/omni/internal/pluginproto"
)

type permissionRig struct {
	t     *testing.T
	pool  *pgxpool.Pool
	store *pluginStore
	perms *permissions.Engine
}

func newPermissionRig(t *testing.T) *permissionRig {
	pool := authzTestPool(t)
	perms := permissions.New(resolvePermissions(pool))
	store := newPluginStore(pool, slog.Default())
	store.invalidate = perms.Invalidate // as main wires it: a decision applies at once
	return &permissionRig{t: t, pool: pool, store: store, perms: perms}
}

func (r *permissionRig) connect(manifest ...string) {
	r.t.Helper()
	r.store.Registered(engine.PluginRegistration{
		PluginID: "c-sprocket", Name: "sprocket", Identity: azPluginUser,
		Permissions: grantsOf(manifest...), Status: engine.StatusReady,
	})
}

// grantsOf reads manifest lines: "read tickets".
func grantsOf(lines ...string) []pluginproto.Grant {
	var out []pluginproto.Grant
	for _, l := range lines {
		action, resource, _ := strings.Cut(l, " ")
		out = append(out, pluginproto.Grant{Resource: resource, Action: action})
	}
	return out
}

func (r *permissionRig) decide(approve bool, lines ...string) int {
	r.t.Helper()
	waiting, err := r.store.decidePermissions(context.Background(),
		permissionDecision{Plugin: "sprocket", Approve: approve, Grants: grantsOf(lines...), By: azAdmin})
	if err != nil {
		r.t.Fatalf("decide %v: %v", lines, err)
	}
	return waiting
}

func (r *permissionRig) can(line string) bool {
	r.t.Helper()
	action, resource, _ := strings.Cut(line, " ")
	ok, err := r.perms.Authorize(context.Background(), permissions.Request{UserID: azPluginUser, ResourceType: resource, Action: action, TargetPath: "system.acme"})
	if err != nil {
		r.t.Fatal(err)
	}
	return ok
}

// requests lists the plugin's requests as "state: permissions".
func (r *permissionRig) requests() []string {
	r.t.Helper()
	rows, err := r.pool.Query(context.Background(),
		`SELECT w.name, a.grants::text FROM tickets t JOIN accessrequests_data a ON a.id = t.id
		   JOIN workflowstates w ON w.id = t.state_id WHERE a.principal_id = $1::uuid ORDER BY t.created_at`, azPluginUser)
	if err != nil {
		r.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var state, raw string
		if err := rows.Scan(&state, &raw); err != nil {
			r.t.Fatal(err)
		}
		grants, err := parseGrants(raw)
		if err != nil {
			r.t.Fatal(err)
		}
		var names []string
		for _, g := range grants {
			names = append(names, grantText(g))
		}
		out = append(out, state+": "+strings.Join(names, ", "))
	}
	return out
}

func (r *permissionRig) status() string {
	r.t.Helper()
	var s string
	if err := r.pool.QueryRow(context.Background(), `SELECT status FROM plugins WHERE name = 'sprocket'`).Scan(&s); err != nil {
		r.t.Fatal(err)
	}
	return s
}

func (r *permissionRig) wantRequests(want ...string) {
	r.t.Helper()
	if got := r.requests(); strings.Join(got, "|") != strings.Join(want, "|") {
		r.t.Errorf("requests = %q, want %q", got, want)
	}
}

// TestDecidePermissions_Integration answers for a manifest one permission at
// a time: each answer applies at once, the request keeps its full list and
// stays open until the last one, and a denial survives a reconnect.
func TestDecidePermissions_Integration(t *testing.T) {
	r := newPermissionRig(t)
	const all = "read tickets, write tickets, read files"
	r.connect("read tickets", "write tickets", "read files")
	r.wantRequests("requested: " + all)

	if n := r.decide(true, "read tickets"); n != 2 {
		t.Errorf("waiting after one approval = %d, want 2", n)
	}
	if !r.can("read tickets") || r.can("write tickets") {
		t.Error("approving one permission did not grant exactly that one")
	}
	if n := r.decide(false, "Write Tickets"); n != 1 {
		t.Errorf("waiting after a denial = %d, want 1", n)
	}
	if r.can("write tickets") {
		t.Error("a denied permission is held")
	}
	r.wantRequests("requested: " + all)
	r.connect("read tickets", "write tickets", "read files")
	r.wantRequests("requested: " + all)
	if s := r.status(); s != engine.StatusNeedsPermissions {
		t.Errorf("status with one waiting = %q", s)
	}

	if n := r.decide(false, "read files"); n != 0 {
		t.Errorf("waiting after the last answer = %d, want 0", n)
	}
	r.wantRequests("approved: " + all)
	if s := r.status(); s != engine.StatusReady {
		t.Errorf("status once all are decided = %q, want ready", s)
	}

	// A reconnect asks for nothing again and leaves the plugin working.
	r.connect("read tickets", "write tickets", "read files")
	r.wantRequests("approved: " + all)
	if s := r.status(); s != engine.StatusReady {
		t.Errorf("status after a reconnect = %q, want ready", s)
	}
	// A new permission is asked for alone.
	r.connect("read tickets", "write tickets", "read files", "delete files")
	r.wantRequests("approved: "+all, "requested: delete files")

	// Approving everything declared does not undo a denial...
	var pluginID string
	if err := r.pool.QueryRow(context.Background(), `SELECT id::text FROM plugins WHERE name = 'sprocket'`).Scan(&pluginID); err != nil {
		t.Fatal(err)
	}
	if _, granted, _, err := r.store.grantDeclared(context.Background(), pluginID); err != nil || granted != 1 {
		t.Errorf("grantDeclared = %d, %v; want only the new permission", granted, err)
	}
	if r.can("write tickets") || !r.can("delete files") {
		t.Error("approving the whole request changed an earlier denial or missed the new permission")
	}
	// ...but deciding on it by name does, both ways.
	r.decide(true, "write tickets")
	if !r.can("write tickets") {
		t.Error("a denied permission could not be approved later")
	}
	r.decide(false, "write tickets")
	if r.can("write tickets") {
		t.Error("an approved permission could not be denied later")
	}

	var body, author string
	if err := r.pool.QueryRow(context.Background(),
		`SELECT body, author_id::text FROM ticketcomments WHERE body LIKE 'Denied: write%'`).Scan(&body, &author); err != nil {
		t.Fatalf("the denial left no comment on the request: %v", err)
	}
	if body != "Denied: write tickets." || author != azAdmin {
		t.Errorf("comment = %q by %s", body, author)
	}
}

// TestDenyPluginRequest_Integration: denying the whole request remembers
// every waiting permission, so the next connect does not ask again.
func TestDenyPluginRequest_Integration(t *testing.T) {
	r := newPermissionRig(t)
	r.connect("read tickets", "read files")
	var ticket string
	if err := r.pool.QueryRow(context.Background(), `SELECT id::text FROM accessrequests_data WHERE principal_id = $1::uuid`, azPluginUser).Scan(&ticket); err != nil {
		t.Fatal(err)
	}
	if err := r.store.denyAccessRequest(context.Background(), ticket, "not now"); err != nil {
		t.Fatal(err)
	}
	r.wantRequests("denied: read tickets, read files")
	r.connect("read tickets", "read files")
	r.wantRequests("denied: read tickets, read files")
	if r.can("read tickets") {
		t.Error("a denied request granted a permission")
	}
}

// TestDecidePermissionsRoute_Integration drives POST
// /plugins/permissions/decide past its gate: what it refuses writes no rule.
func TestDecidePermissionsRoute_Integration(t *testing.T) {
	r := newPermissionRig(t)
	if _, err := r.pool.Exec(context.Background(),
		`INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES ($1::uuid, 'grouproles', 'write', 'allow'), ($1::uuid, 'accessrequests', 'transition', 'allow')`, azAdminRole); err != nil {
		t.Fatal(err)
	}
	r.connect("read tickets", "read files")
	h := pluginPermissionsDecideHandler(r.store, writeScopeGateForTest(r.pool, r.perms), &recordingAdminDB{})
	call := func(user, body string) (int, map[string]any) {
		req := httptest.NewRequest(http.MethodPost, "/plugins/permissions/decide", strings.NewReader(body))
		req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: user, Kind: "human"}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	one := func(plugin, decision, resource string) string {
		return `{"plugin":"` + plugin + `","decision":"` + decision + `","grants":[{"resource":"` + resource + `","action":"read"}]}`
	}
	for _, tc := range []struct {
		name, user, body string
		code             int
	}{
		{"a group manager", azManager, one("sprocket", "approve", "tickets"), http.StatusForbidden},
		{"an undeclared permission", azAdmin, one("sprocket", "approve", "users"), http.StatusBadRequest},
		{"an unknown plugin", azAdmin, one("nope", "approve", "tickets"), http.StatusNotFound},
		{"no permission named", azAdmin, `{"plugin":"sprocket","decision":"approve"}`, http.StatusBadRequest},
		{"an unknown decision", azAdmin, one("sprocket", "maybe", "tickets"), http.StatusBadRequest},
	} {
		if code, out := call(tc.user, tc.body); code != tc.code || out["error"] == nil {
			t.Errorf("%s: %d %v, want %d with an error", tc.name, code, out, tc.code)
		}
	}
	if r.can("read tickets") || r.can("read users") {
		t.Error("a refused decision granted something")
	}
	if code, out := call(azAdmin, one("sprocket", "approve", "tickets")); code != http.StatusOK || out["waiting"] != float64(1) {
		t.Errorf("approve = %d %v, want 200 with one waiting", code, out)
	}
	if !r.can("read tickets") || r.can("read files") {
		t.Error("the route did not grant exactly the named permission")
	}
	if _, err := r.store.decidePermissions(context.Background(), permissionDecision{Plugin: "nope", Grants: grantsOf("read tickets")}); !errors.Is(err, errUnknownPlugin) {
		t.Errorf("unknown plugin err = %v", err)
	}
}
