package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// recordUserHandler records the context user and replies 200.
func recordUserHandler(seen *User) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, ok := UserFromContext(r.Context()); ok {
			*seen = u
		}
		w.WriteHeader(http.StatusOK)
	})
}

func TestMiddleware_NoToken(t *testing.T) {
	a := NewAuthenticator(NewIssuer([]byte("s"), time.Hour), nil, nil)
	rec := httptest.NewRecorder()
	a.Middleware(recordUserHandler(&User{})).ServeHTTP(rec, httptest.NewRequest("POST", "/q", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("missing token: status %d, want 401", rec.Code)
	}
}

func TestMiddleware_ValidJWT(t *testing.T) {
	iss := NewIssuer([]byte("s"), time.Hour)
	version := func(context.Context, string) (int, error) { return 7, nil }
	a := NewAuthenticator(iss, version, nil)
	tok, _ := iss.Issue(User{ID: "u1", PermissionVersion: 7, Kind: "human"})

	var seen User
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/q", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	a.Middleware(recordUserHandler(&seen)).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("valid JWT: status %d, want 200", rec.Code)
	}
	if seen.ID != "u1" || seen.PermissionVersion != 7 {
		t.Errorf("context user = %+v, want id u1 / version 7", seen)
	}
}

func TestMiddleware_StaleVersion(t *testing.T) {
	iss := NewIssuer([]byte("s"), time.Hour)
	version := func(context.Context, string) (int, error) { return 9, nil } // roles moved on
	a := NewAuthenticator(iss, version, nil)
	tok, _ := iss.Issue(User{ID: "u1", PermissionVersion: 7})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/q", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	a.Middleware(recordUserHandler(&User{})).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("stale permission version: status %d, want 401", rec.Code)
	}
}

func TestMiddleware_APIKey(t *testing.T) {
	apiKey := func(_ context.Context, key string) (User, error) {
		if key == "valid-key" {
			return User{ID: "plugin1", Kind: "plugin"}, nil
		}
		return User{}, errStaleToken // stand-in for any lookup failure
	}
	a := NewAuthenticator(NewIssuer([]byte("s"), time.Hour), nil, apiKey)

	var seen User
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/q", nil)
	req.Header.Set("Authorization", "Bearer valid-key")
	a.Middleware(recordUserHandler(&seen)).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || seen.ID != "plugin1" {
		t.Errorf("API-key auth: status %d, user %+v", rec.Code, seen)
	}
}

func TestAudience(t *testing.T) {
	iss := NewIssuer([]byte("s"), time.Hour)
	version := func(context.Context, string) (int, error) { return 1, nil }
	a := NewAuthenticator(iss, version, nil)
	u := User{ID: "u1", PermissionVersion: 1, Kind: "human"}
	plain, _ := iss.Issue(u)
	audA, _ := iss.IssueFor(u, time.Hour, "https://x/mcp")

	status := func(mw func(http.Handler) http.Handler, tok string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/q", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		mw(recordUserHandler(&User{})).ServeHTTP(rec, req)
		return rec.Code
	}
	if got := status(a.Middleware, plain); got != 200 {
		t.Errorf("no-aud under Middleware: %d", got)
	}
	if got := status(a.MiddlewareFor("https://x/mcp"), plain); got != 200 {
		t.Errorf("no-aud under MiddlewareFor: %d", got)
	}
	if got := status(a.MiddlewareFor("https://x/mcp"), audA); got != 200 {
		t.Errorf("aud A under MiddlewareFor(A): %d", got)
	}
	if got := status(a.Middleware, audA); got != 401 {
		t.Errorf("aud A under Middleware: %d, want 401", got)
	}
	if got := status(a.MiddlewareFor("https://x/other"), audA); got != 401 {
		t.Errorf("aud A under MiddlewareFor(B): %d, want 401", got)
	}
	if _, err := a.Authenticate(WithAcceptedAudience(context.Background(), "https://x/mcp"), audA); err != nil {
		t.Errorf("Authenticate with accepted ctx: %v", err)
	}
	if _, err := a.Authenticate(context.Background(), audA); err == nil {
		t.Error("Authenticate with bare ctx admitted an audience token")
	}
	if u, err := iss.Verify(audA); err != nil || u.Audience != "https://x/mcp" {
		t.Errorf("Verify audience = %q, %v", u.Audience, err)
	}
}

func TestDelegatedToken(t *testing.T) {
	iss := NewIssuer([]byte("s"), time.Hour)
	current := 3
	version := func(context.Context, string) (int, error) { return current, nil }
	a := NewAuthenticator(iss, version, nil)
	tok, err := iss.IssueDelegated(User{ID: "u1", PermissionVersion: 3, Kind: "human"}, "plugin-chat", DelegatedTTL)
	if err != nil {
		t.Fatal(err)
	}
	serve := func(mw func(http.Handler) http.Handler) (*httptest.ResponseRecorder, User) {
		var seen User
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/q", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		mw(recordUserHandler(&seen)).ServeHTTP(rec, req)
		return rec, seen
	}
	rec, seen := serve(a.MiddlewareFor(DelegatedAudience))
	if rec.Code != http.StatusOK {
		t.Fatalf("MiddlewareFor(DelegatedAudience): status %d, want 200", rec.Code)
	}
	if seen.ID != "u1" || seen.Actor != "plugin-chat" {
		t.Errorf("context user = %+v, want u1 acted on by plugin-chat", seen)
	}
	rec, _ = serve(a.Middleware)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), errWrongAudience.Error()) {
		t.Errorf("Middleware: status %d body %q, want the wrong-audience 401", rec.Code, rec.Body.String())
	}
	current = 4 // a grant changed
	if rec, _ = serve(a.MiddlewareFor(DelegatedAudience)); rec.Code != http.StatusUnauthorized {
		t.Errorf("after a permission-version change: status %d, want 401", rec.Code)
	}
}

func TestMiddlewareOnly(t *testing.T) {
	iss := NewIssuer([]byte("s"), time.Hour)
	version := func(context.Context, string) (int, error) { return 1, nil }
	apiKey := func(_ context.Context, key string) (User, error) {
		if key == "valid-key" {
			return User{ID: "plugin1", Kind: "plugin"}, nil
		}
		return User{}, errors.New("nope")
	}
	a := NewAuthenticator(iss, version, apiKey)
	a.SetBoundLookup(func(_ context.Context, audience string) (string, bool, error) {
		if audience == "https://app" {
			return "system.acme", true, nil
		}
		if audience == "boom" {
			return "", false, errors.New("lookup failed")
		}
		return "", false, nil
	})

	u := User{ID: "u1", PermissionVersion: 1, Kind: "human"}
	tokBound, _ := iss.IssueFor(u, time.Hour, "https://app")
	tokOther, _ := iss.IssueFor(u, time.Hour, "https://other")
	tokPlain, _ := iss.Issue(u)
	tokDelegated, _ := iss.IssueDelegated(u, "plugin-chat", time.Hour)

	serve := func(tok string) int {
		var seen User
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/q", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		a.MiddlewareOnly("https://app")(recordUserHandler(&seen)).ServeHTTP(rec, req)
		return rec.Code
	}

	if got := serve(tokBound); got != http.StatusOK {
		t.Errorf("bound JWT: status %d, want 200", got)
	}
	// verify GroupBound set
	{
		var seen User
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/q", nil)
		req.Header.Set("Authorization", "Bearer "+tokBound)
		a.MiddlewareOnly("https://app")(recordUserHandler(&seen)).ServeHTTP(rec, req)
		if seen.GroupBound != "system.acme" {
			t.Errorf("GroupBound = %q, want system.acme", seen.GroupBound)
		}
	}
	if got := serve("valid-key"); got != http.StatusUnauthorized {
		t.Errorf("API key: status %d, want 401", got)
	}
	if got := serve(tokPlain); got != http.StatusUnauthorized {
		t.Errorf("plain session: status %d, want 401", got)
	}
	if got := serve(tokDelegated); got != http.StatusUnauthorized {
		t.Errorf("delegated token: status %d, want 401", got)
	}
	if got := serve(tokOther); got != http.StatusUnauthorized {
		t.Errorf("other audience: status %d, want 401", got)
	}
	// unknown audience
	{
		tokUnknown, _ := iss.IssueFor(u, time.Hour, "https://unknown")
		if got := serve(tokUnknown); got != http.StatusUnauthorized {
			t.Errorf("unknown audience: status %d, want 401", got)
		}
	}
	// lookup error
	{
		tokBoom, _ := iss.IssueFor(u, time.Hour, "boom")
		if got := serve(tokBoom); got != http.StatusUnauthorized {
			t.Errorf("lookup error: status %d, want 401", got)
		}
	}
}

func TestIssueDelegatedRefusesBoundUser(t *testing.T) {
	iss := NewIssuer([]byte("s"), time.Hour)
	u := User{ID: "u1", PermissionVersion: 1, Kind: "human", GroupBound: "system.acme"}
	if _, err := iss.IssueDelegated(u, "plugin-chat", time.Hour); err == nil {
		t.Fatal("expected error for bound user")
	}
}
