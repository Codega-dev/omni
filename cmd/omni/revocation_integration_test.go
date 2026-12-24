//go:build integration

package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/omni/internal/auth"
)

func TestRevocation_Integration(t *testing.T) {
	pool := authzTestPool(t)
	ctx := context.Background()
	version := func(user string) int {
		t.Helper()
		var v int
		if err := pool.QueryRow(ctx, `SELECT permission_version FROM users WHERE id = $1`, user).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	// Before the schema change lands, nothing breaks: version 0, nobody
	// disabled, and the trigger stays uninstalled. (The shared authz
	// fixture now ships permission_version, so only the disabled
	// column is added below.)
	if v, err := accountState(ctx, pool, azManager); err != nil || v != 0 {
		t.Fatalf("pre-column account state = %d, %v", v, err)
	}
	if err := ensureGrantVersionTrigger(ctx, pool); err != nil {
		t.Fatalf("trigger probe without the column: %v", err)
	}

	for _, ddl := range []string{
		`ALTER TABLE users ADD COLUMN disabled bool NOT NULL DEFAULT false`,
		`CREATE TABLE apikeys(id uuid PRIMARY KEY DEFAULT gen_random_uuid(), user_id uuid, key_hash text UNIQUE, name text,
		   last_used timestamptz, expires_at timestamptz, created_at timestamptz DEFAULT now())`,
	} {
		if _, err := pool.Exec(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}
	if err := ensureGrantVersionTrigger(ctx, pool); err != nil {
		t.Fatalf("install trigger: %v", err)
	}
	if err := ensureGrantVersionTrigger(ctx, pool); err != nil {
		t.Fatalf("reinstall must be idempotent: %v", err)
	}

	t.Run("grant changes bump the affected users", func(t *testing.T) {
		before := version(azManager)
		if _, err := pool.Exec(ctx, `INSERT INTO memberships(user_id, group_id, group_role_id) VALUES ($1, $2, $3)`, azManager, azTeam, azAcmeRole); err != nil {
			t.Fatal(err)
		}
		if version(azManager) <= before {
			t.Error("a new membership did not bump its user")
		}
		before, adminBefore := version(azManager), version(azAdmin)
		if _, err := pool.Exec(ctx, `UPDATE rolepermissions SET action = 'write' WHERE group_role_id = $1`, azAcmeRole); err != nil {
			t.Fatal(err)
		}
		if version(azManager) <= before {
			t.Error("a role permission change did not bump the role's holders")
		}
		if version(azAdmin) <= adminBefore {
			t.Error("the admin also holds the acme role (team membership) and was not bumped")
		}
		before = version(azManager)
		if _, err := pool.Exec(ctx, `UPDATE groups SET path = 'system.acme2' WHERE id = $1`, azAcme); err != nil {
			t.Fatal(err)
		}
		if version(azManager) <= before {
			t.Error("re-parenting a group did not bump its members")
		}
	})

	t.Run("a disabled account authenticates nowhere", func(t *testing.T) {
		if _, err := pool.Exec(ctx, `INSERT INTO apikeys(user_id, key_hash, name) VALUES ($1, $2, 'k')`, azManager, auth.HashAPIKey("manager-key")); err != nil {
			t.Fatal(err)
		}
		lookup := apiKeyLookup(pool, newPluginRegistry())
		if _, err := lookup(ctx, "manager-key"); err != nil {
			t.Fatalf("an enabled account's key: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE users SET disabled = true WHERE id = $1`, azManager); err != nil {
			t.Fatal(err)
		}
		if _, err := lookup(ctx, "manager-key"); err == nil {
			t.Error("a disabled account's API key still authenticates")
		}
		if _, err := versionLookup(pool)(ctx, azManager); !errors.Is(err, errAccountDisabled) {
			t.Errorf("a disabled account's session: %v", err)
		}
		h := &oidcHandler{pool: pool, log: slog.Default(), issuer: auth.NewIssuer([]byte("test-secret-test-secret-test-sec"), 60e9)}
		if _, err := h.mintCredential(ctx, "", auth.User{ID: azManager, Kind: "human"}, "m@example.com"); !errors.Is(err, errAccountDisabled) {
			t.Errorf("sign-in minted for a disabled account: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE users SET disabled = false WHERE id = $1`, azManager); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("tokens carry the version and die when it moves", func(t *testing.T) {
		issuer := auth.NewIssuer([]byte("test-secret-test-secret-test-sec"), 60e9)
		h := &oidcHandler{pool: pool, log: slog.Default(), issuer: issuer}
		tok, err := h.mintCredential(ctx, "", auth.User{ID: azManager, Kind: "human"}, "m@example.com")
		if err != nil {
			t.Fatal(err)
		}
		authn := auth.NewAuthenticator(issuer, versionLookup(pool), apiKeyLookup(pool, newPluginRegistry()))
		if _, err := authn.Authenticate(ctx, tok); err != nil {
			t.Fatalf("a fresh token must authenticate: %v", err)
		}
		self := selfService{db: pool, log: slog.Default()}
		req := httptest.NewRequest(http.MethodPost, "/auth/signout-everywhere", nil)
		req = req.WithContext(auth.WithUser(ctx, auth.User{ID: azManager, Kind: "human"}))
		rec := httptest.NewRecorder()
		self.signOutEverywhere(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"keys_deleted":1`) {
			t.Fatalf("sign out everywhere: %d %s", rec.Code, rec.Body.String())
		}
		if _, err := authn.Authenticate(ctx, tok); err == nil {
			t.Error("a token survived sign-out-everywhere")
		}
	})

	t.Run("people revoke only their own keys", func(t *testing.T) {
		var adminKey string
		if err := pool.QueryRow(ctx, `INSERT INTO apikeys(user_id, key_hash, name) VALUES ($1, 'h-admin', 'admin key') RETURNING id::text`, azAdmin).Scan(&adminKey); err != nil {
			t.Fatal(err)
		}
		self := selfService{db: pool, log: slog.Default()}
		do := func(user, method, path, id string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(method, path, nil)
			req.SetPathValue("id", id)
			req = req.WithContext(auth.WithUser(ctx, auth.User{ID: user, Kind: "human"}))
			rec := httptest.NewRecorder()
			if method == http.MethodGet {
				self.listKeys(rec, req)
			} else {
				self.revokeKey(rec, req)
			}
			return rec
		}
		if rec := do(azManager, http.MethodDelete, "/auth/keys/"+adminKey, adminKey); rec.Code != http.StatusNotFound {
			t.Errorf("revoking someone else's key: %d, want 404", rec.Code)
		}
		if rec := do(azManager, http.MethodGet, "/auth/keys", ""); strings.Contains(rec.Body.String(), "admin key") {
			t.Error("the key list shows someone else's key")
		}
		if rec := do(azAdmin, http.MethodDelete, "/auth/keys/"+adminKey, adminKey); rec.Code != http.StatusNoContent {
			t.Errorf("revoking one's own key: %d, want 204", rec.Code)
		}
	})
}
