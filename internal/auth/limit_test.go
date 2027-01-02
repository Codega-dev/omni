package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func limitedAuthenticator() *Authenticator {
	return NewAuthenticator(NewIssuer([]byte("test-secret-test-secret-test-sec"), time.Minute),
		func(context.Context, string) (int, error) { return 0, nil },
		func(context.Context, string) (User, error) {
			return User{ID: "u", Kind: "human", Limit: &Limit{Roles: []string{"wiki/reader"}}}, nil
		})
}

// A limited key opens only the endpoints that hold their callers to a limit.
func TestLimitedKeyRoutes(t *testing.T) {
	a := limitedAuthenticator()
	status := func(mw func(http.Handler) http.Handler) int {
		var seen User
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer a-key")
		rec := httptest.NewRecorder()
		mw(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen, _ = UserFromContext(r.Context()) })).ServeHTTP(rec, req)
		if rec.Code == http.StatusOK && seen.Limit == nil {
			t.Error("the limit was lost on the way in")
		}
		return rec.Code
	}
	if got := status(a.Middleware); got != http.StatusUnauthorized {
		t.Errorf("Middleware: %d", got)
	}
	if got := status(a.MiddlewareFor("")); got != http.StatusOK {
		t.Errorf("MiddlewareFor: %d", got)
	}
	if got := status(a.MiddlewareOnly("https://app.example")); got != http.StatusUnauthorized {
		t.Errorf("MiddlewareOnly: %d", got)
	}
	if _, err := a.Authenticate(context.Background(), "a-key"); err == nil {
		t.Error("Authenticate admits it, and the operator gate asks that")
	}
	if u, err := a.AuthenticateConnection(context.Background(), "a-key"); err != nil || u.Limit == nil {
		t.Errorf("AuthenticateConnection: %+v, %v", u, err)
	}
}

// A plugin that acts for a limited key is held to the same limit.
func TestLimitGoesWithADelegatedToken(t *testing.T) {
	iss := NewIssuer([]byte("test-secret-test-secret-test-sec"), time.Minute)
	limit := &Limit{Roles: []string{"wiki/reader"}, InGroups: true, Groups: []string{"org.a"}}
	tok, err := iss.IssueDelegated(User{ID: "u", Kind: "human", Limit: limit}, "plugin", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, err := iss.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	if u.Limit == nil || !u.Limit.InGroups || len(u.Limit.Groups) != 1 || len(u.Limit.Roles) != 1 {
		t.Errorf("limit after the token: %+v", u.Limit)
	}
	if _, _, err := iss.IssueSigningProof(User{ID: "u", Kind: "human", Limit: limit}, time.Now(), SignInEmail, time.Now()); err == nil {
		t.Error("a limited credential got a signing proof")
	}
}

func TestLimitReaches(t *testing.T) {
	l := &Limit{InGroups: true, Groups: []string{"org.a"}}
	for path, want := range map[string]bool{"org.a": true, "org.a.b": true, "org.ab": false, "org": false, "": false} {
		if l.Reaches(path) != want {
			t.Errorf("Reaches(%q) = %v", path, !want)
		}
	}
	if !(*Limit)(nil).Reaches("org") || !(&Limit{}).Reaches("org") {
		t.Error("without groups a limit reaches everywhere")
	}
}
