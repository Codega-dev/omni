package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/engine"
)

// replyConn is a registered plugin connection that answers every request
// with one fixed frame, delivered back through the router.
type replyConn struct {
	router *engine.PluginRouter
	reply  engine.PluginFrame
}

func (c *replyConn) PluginID() string { return "auth-conn" }
func (c *replyConn) Identity() string { return "auth-plugin" }
func (c *replyConn) Close(string)     {}
func (c *replyConn) Send(f engine.PluginFrame) error {
	resp := c.reply
	resp.ID = f.ID
	go c.router.DeliverResponse(c, resp)
	return nil
}

func resolverAnswering(t *testing.T, reply engine.PluginFrame) *oidcHandler {
	t.Helper()
	r := engine.NewPluginRouter()
	if err := r.Register(&replyConn{router: r, reply: reply}, engine.RegisterPayload{Handlers: []string{"auth.resolve"}}); err != nil {
		t.Fatal(err)
	}
	// No pool: reaching the local findOrLink fallback would panic, which is
	// exactly what these cases must never do.
	return &oidcHandler{dispatch: r, log: slog.Default()}
}

func rpcError(code string) engine.PluginFrame {
	payload, _ := json.Marshal(engine.RPCErrorPayload{Code: code, Message: "x"})
	return engine.PluginFrame{Type: engine.FrameRPCError, Payload: payload}
}

// Regression: any plugin error, a policy refusal included, fell back to the
// server's own resolver, so a denial could be overruled by a second opinion.
func TestResolveIdentityHonoursPluginAnswers(t *testing.T) {
	id := auth.Identity{Subject: "s", Email: "a@example.com", EmailVerified: true}

	h := resolverAnswering(t, rpcError("NOT_ALLOWED"))
	if _, err := h.resolveIdentity(context.Background(), "google", id); !errors.Is(err, errSSONotAllowed) {
		t.Errorf("NOT_ALLOWED: err = %v, want errSSONotAllowed", err)
	}

	h = resolverAnswering(t, rpcError("HANDLER_ERROR"))
	if _, err := h.resolveIdentity(context.Background(), "google", id); err == nil || errors.Is(err, errSSONotAllowed) {
		t.Errorf("a plugin fault must fail the login, got %v", err)
	}

	empty, _ := json.Marshal(engine.RPCResponsePayload{Result: json.RawMessage(`{}`)})
	h = resolverAnswering(t, engine.PluginFrame{Type: engine.FrameRPCResponse, Payload: empty})
	if _, err := h.resolveIdentity(context.Background(), "google", id); err == nil {
		t.Error("an answer without a user must fail the login")
	}
}
