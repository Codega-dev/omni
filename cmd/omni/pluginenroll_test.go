package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// enrollStubDB answers plugin-row id lookups for one known row (name,
// enabled, bound identity); everything else delegates to the recorder.
type enrollStubDB struct {
	*recordingDB
	id       string
	name     string
	enabled  bool
	identity string
}

func (d *enrollStubDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "SELECT identity FROM plugins WHERE id") {
		if args[0].(string) != d.id {
			return fakeRow{scan: func(dest ...any) error { return pgx.ErrNoRows }}
		}
		if d.identity == "" {
			return fakeRow{scan: func(dest ...any) error {
				*dest[0].(**string) = nil
				return nil
			}}
		}
		return fakeRow{scan: func(dest ...any) error {
			id := d.identity
			*dest[0].(**string) = &id
			return nil
		}}
	}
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

func enrollTokenRequest(auth, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/plugins/enroll-token", strings.NewReader(body))
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	return r
}

// TestPluginEnroll_ValidTokenIssuesDatedKey pins the redemption path:
// a valid one-time token returns a key whose expires_at sits about 90
// days out, and the identity stays pending until approved (the row is
// upserted pending and no verdict is flipped here).
func TestPluginEnroll_ValidTokenIssuesDatedKey(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())
	s.audit = db

	token, err := s.IssueEnrollToken(context.Background(), "remote-git")
	if err != nil {
		t.Fatalf("IssueEnrollToken: %v", err)
	}
	h := pluginEnrollHandler(s)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/plugin/enroll",
		strings.NewReader(`{"name":"remote-git","token":"`+token+`"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("enroll: code=%d body=%s", w.Code, w.Body.String())
	}
	var got struct {
		APIKey    string `json:"api_key"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil || got.APIKey == "" || got.ExpiresAt == "" {
		t.Fatalf("enroll response = %s, err = %v", w.Body.String(), err)
	}
	exp, err := time.Parse(time.RFC3339, got.ExpiresAt)
	if err != nil {
		t.Fatalf("expires_at = %q, not RFC3339: %v", got.ExpiresAt, err)
	}
	if d := time.Until(exp); d < 89*24*time.Hour || d > 91*24*time.Hour {
		t.Errorf("expires_at in %v, want about 90 days", d)
	}

	// Reuse of the same token is refused: a token works exactly once.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/plugin/enroll",
		strings.NewReader(`{"name":"remote-git","token":"`+token+`"}`)))
	if w.Code != http.StatusForbidden {
		t.Errorf("reuse: code=%d, want 403", w.Code)
	}
}

// TestPluginEnroll_ExpiredTokenRefused pins the expiry half: a token
// whose hash no longer matches a live row is a 403, like a reuse.
func TestPluginEnroll_ExpiredTokenRefused(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())
	s.audit = db

	token, err := s.IssueEnrollToken(context.Background(), "old-plug")
	if err != nil {
		t.Fatalf("IssueEnrollToken: %v", err)
	}
	// Simulate the 24h window lapsing: the stored hash no longer
	// matches a live token.
	db.enroll["old-plug"] = ""
	h := pluginEnrollHandler(s)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/plugin/enroll",
		strings.NewReader(`{"name":"old-plug","token":"`+token+`"}`)))
	if w.Code != http.StatusForbidden {
		t.Errorf("expired: code=%d, want 403", w.Code)
	}
}

// TestPluginEnroll_UnknownNameRefusedWithOneAudit pins the failure
// accounting: an unknown name is a 403 with exactly one audit row.
func TestPluginEnroll_UnknownNameRefusedWithOneAudit(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())
	s.audit = db

	h := pluginEnrollHandler(s)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/plugin/enroll",
		strings.NewReader(`{"name":"missing","token":"does-not-matter"}`)))
	if w.Code != http.StatusForbidden {
		t.Fatalf("unknown name: code=%d, want 403", w.Code)
	}
	n := 0
	for _, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO auditevents") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("audit rows = %d, want exactly one for a refused enrol", n)
	}
}

// TestPluginEnrollToken_Gated pins the admin gate on the mint path:
// no bearer → 401 and no token issued.
func TestPluginEnrollToken_Gated(t *testing.T) {
	db := &recordingDB{}
	s := newPluginStore(db, slog.Default())
	s.audit = db
	h := pluginEnrollTokenHandler(testOperatorGate(t), s)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, enrollTokenRequest("", `{"name":"x"}`))
	if w.Code != http.StatusUnauthorized {
		t.Errorf("no bearer: code=%d, want 401", w.Code)
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, enrollTokenRequest(testOperatorBearer, `{"name":"remote-git"}`))
	if w.Code != http.StatusOK {
		t.Fatalf("mint: code=%d body=%s", w.Code, w.Body.String())
	}
	var got struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(w.Body).Decode(&got); err != nil || got.Token == "" {
		t.Fatalf("mint response = %s, err = %v", w.Body.String(), err)
	}
	// The minted token redeems through the enrol handler.
	eh := pluginEnrollHandler(s)
	w = httptest.NewRecorder()
	eh.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/plugin/enroll",
		strings.NewReader(`{"name":"remote-git","token":"`+got.Token+`"}`)))
	if w.Code != http.StatusOK {
		t.Errorf("redeem minted token: code=%d body=%s", w.Code, w.Body.String())
	}
}

// TestPluginRotate_BootstrapIdentityConflict pins the no-rotation
// rule: a bootstrap identity holds an in-memory key with no apikeys
// row, so rotating it is a 409, never a new key.
func TestPluginRotate_BootstrapIdentityConflict(t *testing.T) {
	db := &recordingDB{hasKeys: map[string]bool{"user-boot": false}}
	stub := &enrollStubDB{recordingDB: db, id: "row-1", name: "boot-plug", enabled: true, identity: "user-boot"}
	s := newPluginStore(stub, slog.Default())
	s.audit = db

	called := false
	h := pluginRotateHandler(testOperatorGate(t), s,
		func(pluginID, key string, expires time.Time) bool {
			called = true
			return true
		})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/plugins/rotate", strings.NewReader(`{"id":"row-1"}`))
	r.Header.Set("Authorization", testOperatorBearer)
	h.ServeHTTP(w, r)
	if w.Code != http.StatusConflict {
		t.Fatalf("rotate bootstrap: code=%d body=%s, want 409", w.Code, w.Body.String())
	}
	if called {
		t.Error("rotate pushed a frame for a bootstrap identity — nothing was rotated")
	}
	for _, st := range db.stmts {
		if strings.Contains(st, "INSERT INTO apikeys") {
			t.Errorf("rotate minted a stored key for a bootstrap identity")
		}
	}
}

// enrollRowDB holds one plugins row with an outstanding token.
type enrollRowDB struct {
	recordingDB
	row   string
	bound string
}

func (d *enrollRowDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "enroll_token_hash = NULL") && args[0].(string) != d.row {
		return fakeRow{scan: func(...any) error { return pgx.ErrNoRows }}
	}
	return d.recordingDB.QueryRow(ctx, sql, args...)
}

func (d *enrollRowDB) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, "SET identity") {
		d.bound = args[0].(string)
	}
	return d.recordingDB.Exec(ctx, sql, args...)
}

// The operator mints a token for "search"; the plugin enrols under its account
// name, "search-plugin".
func TestPluginEnroll_AccountNameFindsThePluginRow(t *testing.T) {
	db := &enrollRowDB{row: "search"}
	s := newPluginStore(db, slog.Default())
	s.audit = db
	post := func(name string) int {
		w := httptest.NewRecorder()
		pluginEnrollHandler(s).ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/plugin/enroll",
			strings.NewReader(`{"name":"`+name+`","token":"t"}`)))
		return w.Code
	}
	if code := post("search-plugin"); code != http.StatusOK || db.bound != "search" {
		t.Errorf("search-plugin: code=%d, bound row %q, want 200 and search", code, db.bound)
	}
	if code := post("wiki-plugin"); code != http.StatusForbidden {
		t.Errorf("another plugin with this token: code=%d, want 403", code)
	}
}
