package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A plugin that serves several groups learns whether the caller holds the grant
// in the one a request is about, and never lends them its own.
func TestCallerMayInvoke(t *testing.T) {
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if got := r.Header.Get("Authorization"); got != "Bearer caller-token" {
			t.Errorf("asked with %q, want the caller's token", got)
		}
		var req struct {
			Variables struct{ Resource, Group string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if req.Variables.Resource != "handler:docs.read" {
			t.Errorf("asked about %q", req.Variables.Resource)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"canPerform": req.Variables.Group == "mine"}})
	}))
	defer srv.Close()
	c, err := NewClient(Credentials{Endpoint: srv.URL, APIKey: "plugin-key"})
	if err != nil {
		t.Fatal(err)
	}
	person := WithCallerToken(WithIdentity(context.Background(), Identity{UserID: "u", Kind: "human"}), "caller-token")
	for group, want := range map[string]bool{"mine": true, "theirs": false} {
		if ok, err := c.CallerMayInvoke(person, "docs.read", group); err != nil || ok != want {
			t.Errorf("%s: %v, %v", group, ok, err)
		}
	}
	asked = 0
	if ok, err := c.CallerMayInvoke(person, "docs.read", ""); ok || err == nil {
		t.Errorf("no group: %v, %v", ok, err)
	}
	nobody := WithIdentity(context.Background(), Identity{UserID: "u", Kind: "human"})
	if ok, err := c.CallerMayInvoke(nobody, "docs.read", "mine"); ok || !errors.Is(err, ErrNoCaller) {
		t.Errorf("without a caller token: %v, %v", ok, err)
	}
	if ok, err := c.CallerMayInvoke(context.Background(), "docs.read", "mine"); ok || err == nil {
		t.Errorf("without a caller: %v, %v", ok, err)
	}
	if ok, err := c.CallerMayInvoke(WithIdentity(context.Background(), Identity{UserID: "p", Kind: "plugin"}), "docs.read", "mine"); !ok || err != nil {
		t.Errorf("another plugin: %v, %v", ok, err)
	}
	if asked != 0 {
		t.Errorf("%d questions sent that had an answer already", asked)
	}
}
