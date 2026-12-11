package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"

	"example.com/omni/internal/auth"
)

// connectionsHandlerWith builds a handler whose plugin describes conns
// (nil = plugin absent, only the legacy table serves).
func connectionsHandlerWith(t *testing.T, conn *fakeAuthConn, legacy map[string]*auth.OIDCProvider) *oidcHandler {
	t.Helper()
	if conn == nil {
		return &oidcHandler{
			providers: legacy,
			log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
	}
	h := thinRouterHandler(t, conn)
	h.providers = legacy
	return h
}

// The connections endpoint lists the enabled plugin connections with
// their display names and login kinds, skipping disabled ones.
func TestConnectionsListsEnabledPluginConnections(t *testing.T) {
	conn := &fakeAuthConn{t: t, describe: `{"connections":[` +
		`{"name":"corp","type":"oidc","display_name":"Corp","login":"oidc","enabled":true},` +
		`{"name":"email","type":"email","display_name":"Email","login":"email","enabled":true},` +
		`{"name":"ad","type":"ad","display_name":"ad","login":"none","enabled":false}]}`}
	h := connectionsHandlerWith(t, conn, nil)
	rec := httptest.NewRecorder()
	h.connectionsHandler(rec, httptest.NewRequest("GET", "/auth/connections", nil))
	res := rec.Result()
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	var out struct {
		Connections []authConnection `json:"connections"`
	}
	body, _ := io.ReadAll(res.Body)
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Connections) != 2 {
		t.Fatalf("connections = %+v, want the 2 enabled", out.Connections)
	}
	if out.Connections[0].DisplayName != "Corp" || out.Connections[0].Login != "oidc" {
		t.Errorf("first = %+v", out.Connections[0])
	}
	if out.Connections[1].Name != "email" || out.Connections[1].Login != "email" {
		t.Errorf("second = %+v", out.Connections[1])
	}
}

// With a plugin connected that omits a legacy name, the endpoint lists the
// union: the legacy provider keeps serving until the plugin lists it,
// matching login/callback's per-name fallback.
func TestConnectionsMergesLegacyWhenPluginOmitsName(t *testing.T) {
	conn := &fakeAuthConn{t: t, describe: `{"connections":[` +
		`{"name":"email","type":"email","display_name":"Email","login":"email","enabled":true}]}`}
	h := connectionsHandlerWith(t, conn, map[string]*auth.OIDCProvider{"google": {}})
	rec := httptest.NewRecorder()
	h.connectionsHandler(rec, httptest.NewRequest("GET", "/auth/connections", nil))
	var out struct {
		Connections []authConnection `json:"connections"`
	}
	body, _ := io.ReadAll(rec.Result().Body)
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Connections) != 2 {
		t.Fatalf("connections = %+v, want plugin email plus legacy google", out.Connections)
	}
	if out.Connections[0].Name != "email" {
		t.Errorf("first = %+v, want the plugin connection first", out.Connections[0])
	}
	got := out.Connections[1]
	if got.Name != "google" || got.Type != "oidc" || got.DisplayName != "Google" || got.Login != "oidc" {
		t.Errorf("second = %+v, want the legacy google provider", got)
	}
}

// A plugin connection wins on name collision: the legacy provider stops
// being listed the moment the plugin lists that name.
func TestConnectionsPluginWinsOnCollision(t *testing.T) {
	conn := &fakeAuthConn{t: t, describe: `{"connections":[` +
		`{"name":"google","type":"oidc","display_name":"Google Plugin","login":"oidc","enabled":true}]}`}
	h := connectionsHandlerWith(t, conn, map[string]*auth.OIDCProvider{"google": {}})
	rec := httptest.NewRecorder()
	h.connectionsHandler(rec, httptest.NewRequest("GET", "/auth/connections", nil))
	var out struct {
		Connections []authConnection `json:"connections"`
	}
	body, _ := io.ReadAll(rec.Result().Body)
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Connections) != 1 {
		t.Fatalf("connections = %+v, want only the plugin connection", out.Connections)
	}
	got := out.Connections[0]
	if got.Name != "google" || got.DisplayName != "Google Plugin" || got.Login != "oidc" {
		t.Errorf("connection = %+v, want the plugin entry", got)
	}
}

// With no plugin connected the endpoint lists the legacy env providers.
func TestConnectionsFallsBackToLegacy(t *testing.T) {
	h := &oidcHandler{
		providers: map[string]*auth.OIDCProvider{"google": {}},
		log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	rec := httptest.NewRecorder()
	h.connectionsHandler(rec, httptest.NewRequest("GET", "/auth/connections", nil))
	var out struct {
		Connections []authConnection `json:"connections"`
	}
	body, _ := io.ReadAll(rec.Result().Body)
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Connections) != 1 {
		t.Fatalf("connections = %+v, want the legacy google provider", out.Connections)
	}
	got := out.Connections[0]
	if got.Name != "google" || got.Type != "oidc" || got.DisplayName != "Google" || got.Login != "oidc" {
		t.Errorf("legacy connection = %+v", got)
	}
}
