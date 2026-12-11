package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"example.com/omni/internal/auth"
)

func TestOAuthDiscoveryDocuments(t *testing.T) {
	m := newOAuthMetadata("https://omni.example.com/")

	rec := httptest.NewRecorder()
	m.protectedResource(rec, httptest.NewRequest("GET", "/.well-known/oauth-protected-resource", nil))
	var pr map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil {
		t.Fatal(err)
	}
	if pr["resource"] != "https://omni.example.com/mcp" ||
		!reflect.DeepEqual(pr["authorization_servers"], []any{"https://omni.example.com"}) ||
		!reflect.DeepEqual(pr["bearer_methods_supported"], []any{"header"}) {
		t.Errorf("protected resource = %v", pr)
	}

	rec = httptest.NewRecorder()
	m.authorizationServer(rec, httptest.NewRequest("GET", "/.well-known/oauth-authorization-server", nil))
	var as map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &as); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"issuer":                                "https://omni.example.com",
		"authorization_endpoint":                "https://omni.example.com/oauth/authorize",
		"token_endpoint":                        "https://omni.example.com/oauth/token",
		"registration_endpoint":                 "https://omni.example.com/oauth/register",
		"response_types_supported":              []any{"code"},
		"grant_types_supported":                 []any{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []any{"S256"},
		"token_endpoint_auth_methods_supported": []any{"none"},
	}
	if !reflect.DeepEqual(as, want) {
		t.Errorf("authorization server = %v", as)
	}
}

func TestMCPUnauthenticatedChallenge(t *testing.T) {
	m := newOAuthMetadata("https://omni.example.com")
	a := auth.NewAuthenticator(auth.NewIssuer([]byte("k"), 0), nil, nil)
	h := m.challenge(a.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Fatal("unauthenticated request reached the handler")
	})))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/mcp", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d", rec.Code)
	}
	want := `Bearer resource_metadata="https://omni.example.com/.well-known/oauth-protected-resource"`
	if got := rec.Header().Get("WWW-Authenticate"); got != want {
		t.Errorf("WWW-Authenticate = %q", got)
	}
}
