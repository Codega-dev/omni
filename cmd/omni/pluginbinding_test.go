package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/engine"
)

// bindingDB answers the two lookups IdentityMayRegister makes: the row's
// bound identity by name, and an account's email by id.
type bindingDB struct {
	bound  map[string]string // plugin name -> bound identity ("" = unbound row)
	emails map[string]string // user id -> email
}

func (d *bindingDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func (d *bindingDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	switch {
	case strings.Contains(sql, "LIMIT 0"): // approval-column probe
		return fakeRow{scan: func(...any) error { return pgx.ErrNoRows }}
	case strings.Contains(sql, "COALESCE(identity"):
		return fakeRow{scan: func(dest ...any) error {
			id, ok := d.bound[args[0].(string)]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(*string) = id
			return nil
		}}
	case strings.Contains(sql, "SELECT email FROM users"):
		return fakeRow{scan: func(dest ...any) error {
			email, ok := d.emails[args[0].(string)]
			if !ok {
				return pgx.ErrNoRows
			}
			*dest[0].(*string) = email
			return nil
		}}
	}
	return fakeRow{scan: func(...any) error { return pgx.ErrNoRows }}
}

func TestIdentityMayRegister(t *testing.T) {
	db := &bindingDB{
		bound: map[string]string{"auth": "id-auth", "git": ""},
		emails: map[string]string{
			"id-auth":     "auth-plugin@localhost",
			"id-auth-new": "auth-plugin@localhost",
			"id-wiki":     "wiki-plugin@localhost",
			"id-git":      "git-plugin@localhost",
			"id-ext":      "ci-bot@example.com",
		},
	}
	store := newPluginStore(db, slog.Default())
	cases := []struct {
		name, identity string
		want           bool
		why            string
	}{
		{"auth", "id-auth", true, "the bound identity"},
		{"auth", "id-wiki", false, "another identity on a bound row"},
		{"auth", "id-auth-new", false, "even a same-named account once bound: rebind is explicit"},
		{"git", "id-git", true, "an unbound row binds its own bootstrap account"},
		{"git", "id-wiki", false, "an unbound row refuses another plugin's bootstrap account"},
		{"newplug", "id-ext", true, "a provisioned key binds a new name; the operator approves it"},
		{"newplug", "id-missing", false, "an unknown account fails closed"},
	}
	for _, c := range cases {
		if got := store.IdentityMayRegister(c.name, c.identity); got != c.want {
			t.Errorf("%s (%s by %s) = %v, want %v", c.why, c.name, c.identity, got, c.want)
		}
	}
}

func TestBootstrapAccountMayBind(t *testing.T) {
	cases := []struct {
		name, email string
		want        bool
	}{
		{"auth", "auth-plugin@localhost", true},
		{"mci", "mci@localhost", true},
		{"mci", "mci-local@localhost", true},
		{"auth", "wiki-plugin@localhost", false},
		{"auth", "authx-plugin@localhost", false},
		{"auth", "svc@example.com", true},
	}
	for _, c := range cases {
		if got := bootstrapAccountMayBind(c.name, c.email); got != c.want {
			t.Errorf("bootstrapAccountMayBind(%q, %q) = %v, want %v", c.name, c.email, got, c.want)
		}
	}
}

// sqlSpy records every statement, then delegates.
type sqlSpy struct {
	registrationDB
	stmts []string
	args  [][]any
}

func (s *sqlSpy) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	s.stmts = append(s.stmts, sql)
	s.args = append(s.args, args)
	return s.registrationDB.QueryRow(ctx, sql, args...)
}

func TestPluginApprove_Rebind(t *testing.T) {
	store, life := lifecycleStore()
	db := &sqlSpy{registrationDB: life}
	store.pool = db
	store.Registered(engine.PluginRegistration{PluginID: "c1", Name: "git"})
	var killedID string
	h := pluginApproveHandler(testOperatorGate(t), store,
		func(id, reason string) bool { killedID = id; return true }, nil)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/approve", testOperatorBearer, `{"id":"id-git","rebind":true}`))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"rebound":true`) {
		t.Fatalf("rebind: code=%d body=%s", w.Code, w.Body.String())
	}
	if killedID != "c1" {
		t.Errorf("killedID = %q, want the live session stopped", killedID)
	}
	var sawRebind bool
	for i, s := range db.stmts {
		if strings.Contains(s, "SET identity = NULL") {
			sawRebind = true
			if got := db.args[i][1]; got != string(engine.ApprovalPending) {
				t.Errorf("rebind verdict = %v, want pending", got)
			}
		}
	}
	if !sawRebind {
		t.Error("rebind never cleared the bound identity")
	}

	w = httptest.NewRecorder()
	h.ServeHTTP(w, lifecycleRequest("/plugins/approve", testOperatorBearer, `{"id":"id-git"}`))
	if w.Code != http.StatusBadRequest {
		t.Errorf("neither approved nor rebind: code=%d, want 400", w.Code)
	}
}
