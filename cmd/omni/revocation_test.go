package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"example.com/omni/internal/auth"
)

// quietDB accepts every statement, so signOutEverywhere's own SQL runs
// without a database; the OAuth grants go to the in-memory store.
type quietDB struct{ recordingAdminDB }

func (*quietDB) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, nil }

func (q *quietDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	_, _ = q.recordingAdminDB.Exec(ctx, sql, args...)
	return pgconn.NewCommandTag("UPDATE 1"), nil
}

func TestSignOutEverywhereRevokesOAuthGrants(t *testing.T) {
	g := newOAuthRig(t)
	_, refresh, _ := g.issueTokens(t, "user-1")
	_, otherRefresh, _ := g.issueTokens(t, "user-2")

	self := selfService{db: &quietDB{}, log: slog.Default(), grants: g.store}
	req := httptest.NewRequest("POST", "/auth/signout-everywhere", nil)
	req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: "user-1", Kind: "human"}))
	rec := httptest.NewRecorder()
	self.signOutEverywhere(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 200 || out["grants_revoked"] != float64(1) {
		t.Fatalf("signout: %d %s", rec.Code, rec.Body)
	}

	refreshForm := func(tok string) url.Values {
		return url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok}, "client_id": {g.clientID}}
	}
	if status, body := g.postToken(t, refreshForm(refresh)); status != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("refresh after sign-out: %d %v", status, body)
	}
	// Only the caller's grants ended.
	if status, _ := g.postToken(t, refreshForm(otherRefresh)); status != 200 {
		t.Errorf("another person's refresh: %d", status)
	}
}
