package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/pluginproto"
)

// TestPluginRouter_DispatchCarriesIdentity proves the server-vouched
// identity rides the rpc.request as its own field, separate from the
// (client-controlled) body.
func TestPluginRouter_DispatchCarriesIdentity(t *testing.T) {
	r := NewPluginRouter()
	reqCh := make(chan RPCRequestPayload, 1)
	conn := &fakePluginConn{
		identity: "plugin-test",
		id:       "p1",
		router:   r,
		auto: func(req PluginFrame) PluginFrame {
			var rp RPCRequestPayload
			_ = json.Unmarshal(req.Payload, &rp)
			reqCh <- rp
			resp, _ := json.Marshal(RPCResponsePayload{Result: json.RawMessage(`"ok"`)})
			return PluginFrame{Type: FrameRPCResponse, Payload: resp}
		},
	}
	r.Register(conn, RegisterPayload{Handlers: []string{"git.read"}})

	id := pluginproto.Identity{UserID: "u1", Email: "ada@x", GroupIDs: []string{"g1"}, Kind: "human"}
	_, err := r.Dispatch(context.Background(), "git.read", id, pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), json.RawMessage(`{"path":"README.md"}`))
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	got := <-reqCh
	if got.Identity.UserID != "u1" || got.Identity.Email != "ada@x" || len(got.Identity.GroupIDs) != 1 {
		t.Errorf("identity not carried: %+v", got.Identity)
	}
	if !strings.Contains(string(got.Body), "README.md") {
		t.Errorf("body not carried: %s", got.Body)
	}
}

// TestPluginHTTP_InjectsVerifiedIdentity_IgnoresBodySpoof is the money
// test: the server builds the envelope identity from the authenticated
// session, NOT from the request body. A client that stuffs a fake
// identity into the body cannot win — the plugin reads the envelope,
// which carries the real user.
func TestPluginHTTP_InjectsVerifiedIdentity_IgnoresBodySpoof(t *testing.T) {
	r := NewPluginRouter()
	reqCh := make(chan RPCRequestPayload, 1)
	conn := &fakePluginConn{
		identity: "plugin-test",
		id:       "p1",
		router:   r,
		auto: func(req PluginFrame) PluginFrame {
			var rp RPCRequestPayload
			_ = json.Unmarshal(req.Payload, &rp)
			reqCh <- rp
			resp, _ := json.Marshal(RPCResponsePayload{Result: json.RawMessage(`"ok"`)})
			return PluginFrame{Type: FrameRPCResponse, Payload: resp}
		},
	}
	r.Register(conn, RegisterPayload{Handlers: []string{"git.write"}})

	h := NewPluginHTTPHandler(r)
	// Stand in for the DB enrichment cmd/server wires.
	h.EnrichIdentity = func(ctx context.Context, base pluginproto.Identity) (pluginproto.Identity, error) {
		base.Email = "ada@example.com"
		base.GroupIDs = []string{"g1", "g2"}
		return base, nil
	}
	// Wrap so the request arrives with an authenticated user, as the
	// real auth middleware would attach.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		req = req.WithContext(auth.WithUser(req.Context(), auth.User{ID: "u1", Kind: "human"}))
		h.ServeHTTP(w, req)
	}))
	defer srv.Close()

	// Client tries to spoof identity in the body.
	body := `{"identity":{"user_id":"HACKER","email":"evil@x"},"path":"finance/refunds.md"}`
	resp, err := http.Post(srv.URL+"/plugin/git.write", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}

	got := <-reqCh
	if got.Identity.UserID != "u1" {
		t.Errorf("envelope UserID = %q, want u1 — the body spoof must not win", got.Identity.UserID)
	}
	if got.Identity.Email != "ada@example.com" {
		t.Errorf("envelope Email = %q, want the enriched server value (not evil@x)", got.Identity.Email)
	}
	if len(got.Identity.GroupIDs) != 2 {
		t.Errorf("envelope GroupIDs = %v, want [g1 g2]", got.Identity.GroupIDs)
	}
	// The body is forwarded verbatim; the plugin simply ignores any
	// identity inside it and reads the envelope instead.
	if !strings.Contains(string(got.Body), "finance/refunds.md") {
		t.Errorf("body not forwarded verbatim: %s", got.Body)
	}
}
