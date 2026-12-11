package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestOAuth is an oauthServer over the in-memory store.
func newTestOAuth(t *testing.T) (*oauthServer, *memOAuthStore) {
	t.Helper()
	st := newMemOAuthStore()
	return &oauthServer{oauthMetadata: newOAuthMetadata("https://omni.example.com"), store: st, log: slog.Default()}, st
}

func register(t *testing.T, o *oauthServer, body string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/oauth/register", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	o.registerClient(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return rec.Code, out
}

func TestOAuthRegisterAcceptsPublicClients(t *testing.T) {
	for _, uri := range []string{"http://127.0.0.1:53211/callback", "http://localhost/cb", "http://[::1]:8080/cb", "https://claude.ai/api/mcp/auth_callback"} {
		o, st := newTestOAuth(t)
		code, out := register(t, o, `{"client_name":"Claude Code","redirect_uris":["`+uri+`"],"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"],"response_types":["code"]}`)
		if code != http.StatusCreated {
			t.Fatalf("%s: status %d body %v", uri, code, out)
		}
		id, _ := out["client_id"].(string)
		c, err := st.client(context.Background(), id)
		if id == "" || err != nil || c.Name != "Claude Code" || c.RedirectURIs[0] != uri {
			t.Errorf("%s: client %q stored %+v err %v", uri, id, c, err)
		}
		if out["token_endpoint_auth_method"] != "none" || out["client_name"] != "Claude Code" {
			t.Errorf("response = %v", out)
		}
	}
}

func TestOAuthRegisterRefusals(t *testing.T) {
	cases := []struct{ name, body, errCode string }{
		{"confidential", `{"client_name":"x","redirect_uris":["https://a.example/cb"],"token_endpoint_auth_method":"client_secret_basic"}`, "invalid_client_metadata"},
		{"http non-loopback", `{"client_name":"x","redirect_uris":["http://evil.example/cb"]}`, "invalid_redirect_uri"},
		{"missing name", `{"redirect_uris":["https://a.example/cb"]}`, "invalid_client_metadata"},
		{"no redirects", `{"client_name":"x"}`, "invalid_redirect_uri"},
		{"custom scheme", `{"client_name":"x","redirect_uris":["myapp://cb"]}`, "invalid_redirect_uri"},
		{"fragment", `{"client_name":"x","redirect_uris":["https://a.example/cb#f"]}`, "invalid_redirect_uri"},
		{"bad grant", `{"client_name":"x","redirect_uris":["https://a.example/cb"],"grant_types":["password"]}`, "invalid_client_metadata"},
		{"bad response type", `{"client_name":"x","redirect_uris":["https://a.example/cb"],"response_types":["token"]}`, "invalid_client_metadata"},
		{"not json", `nope`, "invalid_client_metadata"},
	}
	for _, c := range cases {
		o, st := newTestOAuth(t)
		code, out := register(t, o, c.body)
		if code != http.StatusBadRequest || out["error"] != c.errCode || out["error_description"] == "" {
			t.Errorf("%s: status %d body %v", c.name, code, out)
		}
		if len(st.clients) != 0 {
			t.Errorf("%s: a client was stored", c.name)
		}
	}
}
