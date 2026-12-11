package plugin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
)

// authRecorder answers every request with a GraphQL envelope (or a 401 when
// reject is set) and records each Authorization header.
type authRecorder struct {
	mu     sync.Mutex
	seen   []string
	reject atomic.Bool
}

func (a *authRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	a.seen = append(a.seen, r.Header.Get("Authorization"))
	a.mu.Unlock()
	if a.reject.Load() {
		http.Error(w, "auth: permission version stale; refresh token", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"data":{"ok":true}}`))
}

func (a *authRecorder) last() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.seen) == 0 {
		return ""
	}
	return a.seen[len(a.seen)-1]
}

func TestExecute_BearerFollowsAsCaller(t *testing.T) {
	rec := &authRecorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	var refreshes atomic.Int32
	c, err := NewClient(Credentials{Endpoint: srv.URL, APIKey: "plugin-key", Refresh: func() (string, error) {
		refreshes.Add(1)
		return "fresh-key", nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := WithCallerToken(context.Background(), "caller-token")

	if _, err := c.Execute(req, "{ ok }", nil); err != nil {
		t.Fatal(err)
	}
	if got := rec.last(); got != "Bearer plugin-key" {
		t.Errorf("no wrapper: sent %q, want the plugin key", got)
	}

	asCaller, err := AsCaller(req)
	if err != nil {
		t.Fatalf("AsCaller: %v", err)
	}
	if _, err := c.Execute(asCaller, "{ ok }", nil); err != nil {
		t.Fatal(err)
	}
	if got := rec.last(); got != "Bearer caller-token" {
		t.Errorf("AsCaller: sent %q, want the caller token", got)
	}
	if got := c.Bearer(asCaller); got != "caller-token" {
		t.Errorf("Bearer under AsCaller = %q", got)
	}

	if _, err := c.Execute(AsSelf(asCaller), "{ ok }", nil); err != nil {
		t.Fatal(err)
	}
	if got := rec.last(); got != "Bearer plugin-key" {
		t.Errorf("AsSelf: sent %q, want the plugin key", got)
	}
	if got := c.Bearer(AsSelf(asCaller)); got != "plugin-key" {
		t.Errorf("Bearer under AsSelf = %q", got)
	}

	// A rejected caller token is returned, never answered with a refresh of
	// the plugin's own key.
	rec.reject.Store(true)
	if _, err := c.Execute(asCaller, "{ ok }", nil); err == nil {
		t.Error("401 under AsCaller returned no error")
	}
	if n := refreshes.Load(); n != 0 {
		t.Errorf("401 under AsCaller refreshed the plugin key %d times", n)
	}
	if got := c.APIKey(); got != "plugin-key" {
		t.Errorf("plugin key changed to %q", got)
	}
}

func TestAsCaller_NoToken(t *testing.T) {
	if _, err := AsCaller(context.Background()); !errors.Is(err, ErrNoCaller) {
		t.Errorf("AsCaller on a bare context: %v, want ErrNoCaller", err)
	}
	if _, err := AsCaller(WithCallerToken(context.Background(), "")); !errors.Is(err, ErrNoCaller) {
		t.Errorf("AsCaller with an empty token: %v, want ErrNoCaller", err)
	}
}
