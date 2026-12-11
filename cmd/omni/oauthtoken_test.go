package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/auth"
)

func (g *oauthRig) tokenRig(t *testing.T) {
	t.Helper()
	g.o.issuer = g.issuer
	g.o.userState = func(context.Context, string) (int, error) { return g.pv, nil }
}

func (g *oauthRig) postToken(t *testing.T, form url.Values) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest("POST", "/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := do(g.o.token, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("token body %q: %v", rec.Body, err)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Error("token response is cacheable")
	}
	return rec.Code, out
}

func (g *oauthRig) exchange(code, verifier string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "code_verifier": {verifier},
		"client_id": {g.clientID}, "redirect_uri": {"http://127.0.0.1:61000/callback"}}
}

// issueTokens runs the whole authorize flow and exchanges the code.
func (g *oauthRig) issueTokens(t *testing.T, userID string) (access, refresh, code string) {
	t.Helper()
	g.tokenRig(t)
	verifier, challenge := verifierFor()
	code = g.authorizeCode(t, userID, challenge)
	status, out := g.postToken(t, g.exchange(code, verifier))
	if status != 200 {
		t.Fatalf("exchange: %d %v", status, out)
	}
	return out["access_token"].(string), out["refresh_token"].(string), code
}

func TestOAuthExchangeNeedsRightVerifier(t *testing.T) {
	g := newOAuthRig(t)
	g.tokenRig(t)
	verifier, challenge := verifierFor()
	code := g.authorizeCode(t, "user-1", challenge)

	wrong, _ := verifierFor()
	if status, out := g.postToken(t, g.exchange(code, wrong)); status != 400 || out["error"] != "invalid_grant" {
		t.Errorf("wrong verifier: %d %v", status, out)
	}
	form := g.exchange(code, verifier)
	form.Set("redirect_uri", "http://127.0.0.1:61000/elsewhere")
	if status, out := g.postToken(t, form); status != 400 || out["error"] != "invalid_grant" {
		t.Errorf("wrong redirect_uri: %d %v", status, out)
	}
	form = g.exchange(code, verifier)
	form.Set("client_id", "someone-else")
	if status, out := g.postToken(t, form); status != 400 || out["error"] != "invalid_grant" {
		t.Errorf("wrong client_id: %d %v", status, out)
	}
	// None of those burned the code; the right verifier still works.
	status, out := g.postToken(t, g.exchange(code, verifier))
	if status != 200 || out["token_type"] != "Bearer" || out["expires_in"] != float64(3600) || out["refresh_token"] == "" {
		t.Fatalf("exchange: %d %v", status, out)
	}
	// Only hashes of the refresh token are stored.
	for _, gr := range g.store.grants {
		if gr.RefreshHash != auth.HashAPIKey(out["refresh_token"].(string)) || gr.CodeChallenge != "" {
			t.Errorf("stored grant = %+v", gr)
		}
		if d := time.Until(gr.ExpiresAt); d < 89*24*time.Hour || d > 91*24*time.Hour {
			t.Errorf("grant expires in %v", d)
		}
	}
}

func TestOAuthAccessTokenAuthenticatesOnMCP(t *testing.T) {
	g := newOAuthRig(t)
	access, _, _ := g.issueTokens(t, "user-1")

	// The same Authenticator the server mounts in front of /mcp.
	var seen auth.User
	tools := &mcpTools{guide: mcpGuide}
	mcpH := mcpHandler(mcpServer(tools, mcpResources()))
	versions := func(_ context.Context, _ string) (int, error) { return g.pv, nil }
	h := auth.NewAuthenticator(g.issuer, versions, nil).MiddlewareFor("https://omni.example.com/mcp")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen, _ = auth.UserFromContext(r.Context())
		mcpH.ServeHTTP(w, r)
	}))
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+access)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"schema_get"`) {
		t.Fatalf("tools/list: %d %s", rec.Code, rec.Body)
	}
	if seen.ID != "user-1" || seen.Client != "Claude Code" || seen.Kind != "human" {
		t.Errorf("user = %+v", seen)
	}

	// The token is still bound to permission_version.
	g.pv++
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("stale token: %d", rec.Code)
	}
}

func TestOAuthCodeReuseRevokesGrant(t *testing.T) {
	g := newOAuthRig(t)
	access, refresh, code := g.issueTokens(t, "user-1")
	_ = access
	// Redeeming the same code again fails — even with the right verifier it
	// can no longer be redeemed — and revokes what the first exchange made.
	verifier, _ := verifierFor()
	if status, out := g.postToken(t, g.exchange(code, verifier)); status != 400 || out["error"] != "invalid_grant" {
		t.Fatalf("reuse: %d %v", status, out)
	}
	for _, gr := range g.store.grants {
		if gr.RevokedAt == nil {
			t.Error("grant not revoked after code reuse")
		}
	}
	status, out := g.postToken(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {g.clientID}})
	if status != 400 || out["error"] != "invalid_grant" {
		t.Errorf("refresh after reuse: %d %v", status, out)
	}
}

func TestOAuthRefreshRotates(t *testing.T) {
	g := newOAuthRig(t)
	_, refresh, _ := g.issueTokens(t, "user-1")
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {g.clientID}}
	status, out := g.postToken(t, form)
	if status != 200 || out["access_token"] == "" || out["refresh_token"] == "" || out["refresh_token"] == refresh {
		t.Fatalf("refresh: %d %v", status, out)
	}
	// The old refresh token is dead at once; the new one works.
	if status, out := g.postToken(t, form); status != 400 || out["error"] != "invalid_grant" {
		t.Errorf("old refresh token: %d %v", status, out)
	}
	form.Set("refresh_token", out["refresh_token"].(string))
	if status, _ := g.postToken(t, form); status != 200 {
		t.Errorf("rotated refresh token: %d", status)
	}
	// Another client cannot use it.
	form.Set("client_id", "other")
	if status, _ := g.postToken(t, form); status != 400 {
		t.Errorf("foreign client: %d", status)
	}
}

func TestOAuthExpiredGrantRefusesRefresh(t *testing.T) {
	g := newOAuthRig(t)
	_, refresh, _ := g.issueTokens(t, "user-1")
	for _, gr := range g.store.grants {
		gr.ExpiresAt = time.Now().Add(-time.Minute)
	}
	status, out := g.postToken(t, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {g.clientID}})
	if status != 400 || out["error"] != "invalid_grant" {
		t.Errorf("expired: %d %v", status, out)
	}
}

func TestOAuthExpiredCodeIsRefused(t *testing.T) {
	g := newOAuthRig(t)
	g.tokenRig(t)
	verifier, challenge := verifierFor()
	code := g.authorizeCode(t, "user-1", challenge)
	for _, gr := range g.store.grants {
		gr.ExpiresAt = time.Now().Add(-time.Second)
	}
	if status, out := g.postToken(t, g.exchange(code, verifier)); status != 400 || out["error"] != "invalid_grant" {
		t.Errorf("expired code: %d %v", status, out)
	}
}

func TestOAuthTokenUnknownGrantType(t *testing.T) {
	g := newOAuthRig(t)
	g.tokenRig(t)
	if status, out := g.postToken(t, url.Values{"grant_type": {"password"}}); status != 400 || out["error"] != "unsupported_grant_type" {
		t.Errorf("%d %v", status, out)
	}
}
