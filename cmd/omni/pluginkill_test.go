package main

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"example.com/omni/internal/engine"
)

func killRequest(auth, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/plugins/kill", strings.NewReader(body))
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	return r
}

// resolveStubDB answers id lookups for one known row; everything else
// delegates to the recorder.
type resolveStubDB struct {
	*recordingDB
	id      string
	name    string
	enabled bool
}

func (d *resolveStubDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "FROM plugins WHERE id =") {
		if args[0].(string) != d.id {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		return fakeRow{scan: func(dest ...any) error {
			*dest[0].(*string) = d.name
			*dest[1].(*bool) = d.enabled
			return nil
		}}
	}
	return d.recordingDB.QueryRow(ctx, sql, args...)
}

func TestPluginKill_GateAndResolution(t *testing.T) {
	db := &resolveStubDB{recordingDB: &recordingDB{}, id: "id-git", name: "git", enabled: true}
	store := newPluginStore(db, slog.Default())
	store.Registered(engine.PluginRegistration{PluginID: "c1", Name: "git"})

	var killedID string
	h := pluginKillHandler(testOperatorGate(t), store, func(id, reason string) bool {
		killedID = id
		return true
	})

	// Wrong token → 401, kill never invoked.
	w := httptest.NewRecorder()
	h.ServeHTTP(w, killRequest("Bearer nope", `{"id":"id-git"}`))
	if w.Code != http.StatusUnauthorized || killedID != "" {
		t.Fatalf("bad token: code=%d killed=%q", w.Code, killedID)
	}

	// Unknown id → 404.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, killRequest(testOperatorBearer, `{"id":"id-nope"}`))
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown plugin: code=%d", w.Code)
	}

	// Connected plugin → kill called with the store's current pluginID.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, killRequest(testOperatorBearer, `{"id":"id-git"}`))
	if w.Code != http.StatusOK || killedID != "c1" {
		t.Fatalf("kill: code=%d killedID=%q, want 200/c1", w.Code, killedID)
	}
	if !strings.Contains(w.Body.String(), `"killed":true`) {
		t.Errorf("body = %s", w.Body.String())
	}

	// Missing id → 400; GET → 405.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, killRequest(testOperatorBearer, `{}`))
	if w.Code != http.StatusBadRequest {
		t.Errorf("empty id: code=%d", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/plugins/kill", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: code=%d", w.Code)
	}
}

// TestPluginKill_EmptyBearerNeverMatches: a gate without an authenticator
// or pool admits nobody, so a bare bearer header is refused.
func TestPluginKill_EmptyBearerNeverMatches(t *testing.T) {
	db := &resolveStubDB{recordingDB: &recordingDB{}, id: "id-git", name: "git", enabled: true}
	store := newPluginStore(db, slog.Default())
	h := pluginKillHandler(&adminGate{}, store, func(string, string) bool { return true })
	w := httptest.NewRecorder()
	h.ServeHTTP(w, killRequest("Bearer ", `{"id":"id-git"}`))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("empty token matched: code=%d", w.Code)
	}
}
