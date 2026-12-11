package main

import (
	"net/http/httptest"
	"testing"
)

// The flow cookies are Secure exactly when the public origin is https: a
// browser drops a Secure cookie on a plain-http origin, so a development
// server on http://localhost could never finish a sign-in.
func TestOAuthCookiesAreSecureOnlyOnAnHTTPSOrigin(t *testing.T) {
	for _, tc := range []struct {
		origin string
		secure bool
	}{
		{"https://omni.example.com", true},
		{"http://localhost:8080", false},
	} {
		rec := httptest.NewRecorder()
		setOAuthSession(rec, "tok", httpsOrigin(tc.origin))
		clearOAuthCookie(rec, oauthPendingCookie, httpsOrigin(tc.origin))
		cookies := rec.Result().Cookies()
		if len(cookies) != 2 {
			t.Fatalf("%s: %d cookies, want 2", tc.origin, len(cookies))
		}
		for _, c := range cookies {
			if c.Secure != tc.secure {
				t.Errorf("%s: cookie %s Secure = %v, want %v", tc.origin, c.Name, c.Secure, tc.secure)
			}
		}
	}
}
