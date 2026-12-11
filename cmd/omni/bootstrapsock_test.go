package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBootstrapNameAllowed(t *testing.T) {
	cases := []struct {
		name, user string
		want       bool
	}{
		{"auth-plugin", "omni-auth", true},
		{"git-plugin", "omni-git", true},
		{"auth-plugin", "omni-wiki", false}, // another plugin's account
		{"auth-plugin", "omni-app", false},  // the server's own account
		{"auth-plugin", "root", false},
		{"auth-plugin", "", false},
		{"-plugin", "omni-", false},
	}
	for _, c := range cases {
		if got := bootstrapNameAllowed(c.name, c.user); got != c.want {
			t.Errorf("bootstrapNameAllowed(%q, %q) = %v, want %v", c.name, c.user, got, c.want)
		}
	}
}

// Regression: loopback bootstrap returned an existing plugin's key to any
// local caller that named it. On the socket only the plugin's own system
// user gets it.
func TestPeerBootstrapHandler(t *testing.T) {
	reg := newPluginRegistry()
	authKey := reg.getOrCreate("auth-plugin")
	call := func(user string, known bool) *httptest.ResponseRecorder {
		h := peerBootstrapHandler(reg, func(*http.Request) (string, bool) { return user, known }, slog.Default())
		req := httptest.NewRequest(http.MethodPost, "/plugin/bootstrap", strings.NewReader(`{"name":"auth-plugin"}`))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, c := range []struct {
		user  string
		known bool
	}{{"omni-wiki", true}, {"ricoc", true}, {"", false}} {
		rec := call(c.user, c.known)
		if rec.Code != http.StatusForbidden {
			t.Errorf("caller %q: status %d, want 403", c.user, rec.Code)
		}
		if strings.Contains(rec.Body.String(), authKey) {
			t.Errorf("caller %q received the auth plugin's key", c.user)
		}
	}
	rec := call("omni-auth", true)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), authKey) {
		t.Fatalf("the plugin's own user: status %d body %s", rec.Code, rec.Body.String())
	}
}
