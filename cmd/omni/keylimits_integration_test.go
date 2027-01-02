//go:build integration

package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/permissions"
)

// A key that a person makes for a program does what its role allows, where they
// may do it themselves, and is a full key nowhere.
func TestLimitedKeys_Integration(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()
	const readerRole = "20000000-0000-0000-0000-0000000000a1"
	for _, sql := range []string{
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS disabled bool NOT NULL DEFAULT false`,
		`CREATE TABLE apikeys(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid, key_hash text UNIQUE, name text,
		   last_used timestamptz, expires_at timestamptz, limits jsonb, created_at timestamptz DEFAULT now())`,
		`INSERT INTO grouproles(id, group_id, name, template) VALUES ('` + readerRole + `', '` + azGlobex + `', 'reader', 'wiki/reader')`,
		// A role that only has the template's name gives nothing away.
		`INSERT INTO grouproles(id, group_id, name) VALUES ('20000000-0000-0000-0000-0000000000a2', '` + azAcme + `', 'wiki/reader')`,
		`INSERT INTO rolepermissions(group_role_id, resource, action, effect) VALUES
		   ('` + readerRole + `', 'handler:page', 'invoke', 'allow'),
		   ('20000000-0000-0000-0000-0000000000a2', 'handler:save', 'invoke', 'allow'),
		   ('` + azAcmeRole + `', 'handler:page', 'invoke', 'allow'),
		   ('` + azAcmeRole + `', 'handler:save', 'invoke', 'allow')`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	self := selfService{db: pool, log: slog.Default()}
	do := func(h http.HandlerFunc, method, body string, u auth.User) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/auth/keys", strings.NewReader(body)).WithContext(auth.WithUser(ctx, u))
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}
	manager := auth.User{ID: azManager, Kind: "human"}
	issuer := auth.NewIssuer([]byte("test-secret-test-secret-test-sec"), time.Minute)
	authn := auth.NewAuthenticator(issuer, versionLookup(pool), apiKeyLookup(pool, newPluginRegistry()))
	perms := permissions.New(resolvePermissions(pool))
	perms.SetLimits(engineLimit, resolveCeiling(pool))

	makeKey := func(body string) (key, id string) {
		t.Helper()
		rec := do(self.makeKey, http.MethodPost, body, manager)
		var out struct{ ID, Key string }
		if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Key == "" || out.ID == "" {
			t.Fatalf("make a key: %d %s", rec.Code, rec.Body)
		}
		return out.Key, out.ID
	}
	as := func(key string) (caller auth.User) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		authn.MiddlewareFor("")(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { caller, _ = auth.UserFromContext(r.Context()) })).ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("the key is refused: %s", rec.Body)
		}
		return caller
	}
	may := func(u auth.User, handler, target string) bool {
		t.Helper()
		ok, err := perms.Authorize(auth.WithUser(ctx, u), permissions.Request{UserID: u.ID, ResourceType: "handler:" + handler, Action: "invoke", TargetPath: target})
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	path := func(group string) (p string) {
		if err := pool.QueryRow(ctx, `SELECT path::text FROM groups WHERE id = $1`, group).Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	if !may(manager, "save", "") {
		t.Fatal("the manager may not save, so the rest proves nothing")
	}
	key, id := makeKey(`{"name":"reports","roles":["wiki/reader"]}`)
	u := as(key)
	if u.KeyID != id || u.Limit == nil {
		t.Fatalf("caller = %+v", u)
	}
	if !may(u, "page", "") || may(u, "save", "") {
		t.Error("the key does not do exactly what its role allows")
	}
	if _, err := authn.Authenticate(ctx, key); err == nil {
		t.Error("the key passes where only a full credential should")
	}

	key, _ = makeKey(`{"name":"one group","roles":["wiki/reader"],"groups":["` + azTeam + `"]}`)
	team := as(key)
	if !may(team, "page", "") || !may(team, "page", path(azTeam)) || may(team, "page", path(azAcme)) {
		t.Error("the key is not held to its group")
	}
	set, err := groupResolver(pool)(auth.WithUser(ctx, team))
	if err != nil || slices.Contains(set.Visible, azAcme) || !slices.Contains(set.Visible, azTeam) || len(set.Ancestors) > 0 {
		t.Errorf("groups of the key = %+v, %v", set, err)
	}
	var ids []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(x) FROM (`+callerGroupsSQL+`) AS q(x)`, azManager, callerGroupPaths(auth.WithUser(ctx, team))).Scan(&ids); err != nil || !slices.Equal(ids, []string{azTeam}) {
		t.Errorf("groups a plugin is told = %v, %v", ids, err)
	}
	if err := pool.QueryRow(ctx, `SELECT array_agg(x) FROM (`+callerGroupsSQL+`) AS q(x)`, azManager, callerGroupPaths(auth.WithUser(ctx, manager))).Scan(&ids); err != nil || !slices.Contains(ids, azAcme) {
		t.Errorf("groups a plugin is told of the person themselves = %v, %v", ids, err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM groups WHERE id = $1`, azTeam); err != nil {
		t.Fatal(err)
	}
	if may(as(key), "page", "") {
		t.Error("the key opens everything once its group is gone")
	}

	for _, bad := range []string{
		`{"name":"","roles":["wiki/reader"]}`,
		`{"name":"all"}`,
		`{"name":"x","roles":["wiki/nobody"]}`,
		`{"name":"x","roles":["wiki/reader"],"groups":["` + azGlobex + `"]}`,
		`{"name":"x","roles":["wiki/reader"],"expires_in_days":4000}`,
		`nonsense`,
	} {
		if rec := do(self.makeKey, http.MethodPost, bad, manager); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", bad, rec.Code, rec.Body)
		}
	}
	if rec := do(self.makeKey, http.MethodPost, `{"name":"x","roles":["wiki/reader"]}`, auth.User{ID: azPluginUser, Kind: "plugin"}); rec.Code != http.StatusForbidden {
		t.Errorf("a plugin made a key: %d", rec.Code)
	}

	var list struct{ Keys []ownKey }
	if err := json.Unmarshal(do(self.listKeys, http.MethodGet, "", u).Body.Bytes(), &list); err != nil || len(list.Keys) != 2 {
		t.Fatalf("list = %+v, %v", list, err)
	}
	for _, k := range list.Keys {
		if k.Limits == nil || !slices.Equal(k.Limits.Roles, []string{"wiki/reader"}) || k.Current != (k.ID == id) || k.LastUsed == nil {
			t.Errorf("listed key = %+v", k)
		}
	}
}
