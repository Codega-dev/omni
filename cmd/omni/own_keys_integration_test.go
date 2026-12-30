//go:build integration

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

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
	"example.com/omni/internal/permissions"
)

// The page of access tokens: everybody handles their own keys, an operator those of all,
// and no key is made that does more than the one that asks for it.
func TestAccessTokensPage_Integration(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()
	for _, sql := range []string{
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS disabled bool NOT NULL DEFAULT false`,
		`ALTER TABLE users ADD COLUMN IF NOT EXISTS name text`,
		`CREATE TABLE apikeys(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid, key_hash text UNIQUE, name text,
		   last_used timestamptz, expires_at timestamptz, limits jsonb, created_at timestamptz DEFAULT now())`,
		`INSERT INTO grouproles(id, group_id, name, template) VALUES ('20000000-0000-0000-0000-0000000000a1', '` + azGlobex + `', 'reader', 'wiki/wiki_reader')`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	perms := permissions.New(resolvePermissions(pool))
	h := engine.NewPluginHTTPHandler(engine.NewPluginRouter())
	h.Authorize = func(ctx context.Context, action, resource string) error {
		u, _ := auth.UserFromContext(ctx)
		if ok, err := perms.Authorize(ctx, permissions.Request{UserID: u.ID, ResourceType: resource, Action: action}); err != nil || !ok {
			return errors.New("no")
		}
		return nil
	}
	h.Own = keysPage{keys: selfService{db: pool, log: slog.Default()}, may: h.Authorize}.handlers()
	for range 2 { // each boot does it
		if err := grantOwnHandlers(ctx, pool, h.Own); err != nil {
			t.Fatal(err)
		}
	}
	var grants int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM rolepermissions WHERE resource LIKE 'handler:omni.%'`).Scan(&grants); err != nil || grants != 2 {
		t.Errorf("%d grants, %v; want one for each handler that needs it, of the real system_admin", grants, err)
	}
	type row struct {
		Key, Label, Detail string
		Record             map[string]any
	}
	type answer struct {
		Rows                          []row
		Total                         int
		Listed, None, Everybody, Made bool
		ID, Key, Message              string
	}
	call := func(u auth.User, name, body string) (code int, out answer) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/plugin/omni."+name, strings.NewReader(body)).WithContext(auth.WithUser(ctx, u))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	admin, manager := auth.User{ID: azAdmin, Kind: "human"}, auth.User{ID: azManager, Kind: "human"}

	if _, got := call(manager, "keys.list", `{"rows":true}`); !got.None || got.Listed || got.Everybody || got.Total != 0 {
		t.Errorf("before there is a key: %+v", got)
	}
	if _, got := call(manager, "keys.choices", `{"of":"access"}`); len(got.Rows) != 1 || got.Rows[0].Key != "wiki/wiki_reader" || got.Rows[0].Label != "reader of wiki" {
		t.Errorf("what a key can be made for: %+v", got.Rows)
	}
	if _, got := call(manager, "keys.choices", `{"of":"access","access":[{"label":"Read","roles":["a/b","c/d"]}]}`); len(got.Rows) != 1 || got.Rows[0].Key != "a/b c/d" || got.Rows[0].Label != "Read" {
		t.Errorf("what the application offers: %+v", got.Rows)
	}
	for body, want := range map[string]string{
		`{"name":" ","access":"wiki/wiki_reader","days":"30"}`:  "Say what it is for",
		`{"name":"x","access":"","days":"30"}`:                  "roles says what the key may do",
		`{"name":"x","access":"wiki/nobody","days":"30"}`:       "no role template wiki/nobody",
		`{"name":"x","access":"wiki/wiki_reader","days":"x"}`:   "Choose for how many days",
		`{"name":"x","access":"wiki/wiki_reader","days":"999"}`: "expires_in_days is not between",
	} {
		if code, got := call(manager, "keys.make", body); code == http.StatusOK || !strings.HasPrefix(got.Message, want) {
			t.Errorf("%s: %d %+v", body, code, got)
		}
	}
	code, made := call(manager, "keys.make", `{"name":"reports","access":"wiki/wiki_reader","days":"30"}`)
	if code != http.StatusOK || made.Key == "" || !made.Made {
		t.Fatalf("make: %d", code)
	}
	limited := manager
	limited.Limit = &auth.Limit{Roles: []string{"wiki/wiki_reader"}}
	for _, name := range []string{"keys.list", "keys.make", "keys.revoke", "keys.everybody", "keys.revoke_any"} {
		if code, _ := call(limited, name, `{"name":"more","access":"wiki/wiki_reader","days":"30","id":"`+made.ID+`"}`); code != http.StatusForbidden {
			t.Errorf("%s with the limited key: %d", name, code)
		}
	}
	_, got := call(manager, "keys.list", `{"rows":true,"access":[{"label":"Read only","roles":["wiki/wiki_reader"]}]}`)
	if len(got.Rows) != 1 || got.Rows[0].Label != "reports" || !strings.HasPrefix(got.Rows[0].Detail, "Read only · made ") || strings.Contains(got.Rows[0].Detail, made.Key) {
		t.Errorf("their keys: %+v", got.Rows)
	}

	if code, _ := call(manager, "keys.everybody", `{"rows":true}`); code != http.StatusForbidden {
		t.Errorf("everybody's keys for a manager: %d", code)
	}
	if code, _ := call(admin, "keys.revoke", `{"id":"`+made.ID+`"}`); code == http.StatusOK {
		t.Error("somebody else's key is revoked as one's own")
	}
	if _, got := call(admin, "keys.list", `{}`); !got.Everybody {
		t.Error("the operator is not offered everybody's keys")
	}
	if _, got := call(admin, "keys.everybody", `{"rows":true,"limit":50}`); got.Total != 1 || len(got.Rows) != 1 || !strings.HasPrefix(got.Rows[0].Detail, "manager@example.com · reader of wiki") {
		t.Errorf("everybody's keys: %+v", got)
	}
	if code, _ := call(manager, "keys.revoke_any", `{"id":"`+made.ID+`"}`); code != http.StatusForbidden {
		t.Errorf("a manager revokes any key: %d", code)
	}
	if code, got := call(admin, "keys.revoke_any", `{"id":"`+made.ID+`"}`); code != http.StatusOK || got.Message != "Revoked." {
		t.Errorf("revoke: %d %+v", code, got)
	}
	if _, got := call(admin, "keys.revoke_any", `{"id":"`+made.ID+`"}`); got.Message != "It is not there any more." {
		t.Errorf("revoke again: %+v", got)
	}
}
