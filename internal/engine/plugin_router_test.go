package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"example.com/omni/internal/pluginproto"
	"time"
)

// fakePluginConn captures every frame the router sends so the test
// can synthesize responses. ID generation is left to the router.
type fakePluginConn struct {
	id       string
	identity string
	mu       sync.Mutex
	sent     []PluginFrame
	closed   string // reason from Close; "" = still open
	router   *PluginRouter
	// auto, when non-nil, is called for each rpc.request to produce a
	// synthetic reply. The reply is dispatched back through the
	// router via DeliverResponse, simulating the plugin's WS reply.
	auto func(req PluginFrame) PluginFrame
}

func (f *fakePluginConn) PluginID() string { return f.id }

func (f *fakePluginConn) Identity() string { return f.identity }

func (f *fakePluginConn) Close(reason string) {
	f.mu.Lock()
	f.closed = reason
	f.mu.Unlock()
}

func (f *fakePluginConn) closedReason() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakePluginConn) Send(frame PluginFrame) error {
	f.mu.Lock()
	f.sent = append(f.sent, frame)
	f.mu.Unlock()
	if f.auto != nil && frame.Type == FrameRPCRequest {
		go func() {
			reply := f.auto(frame)
			reply.ID = frame.ID
			f.router.DeliverResponse(f, reply)
		}()
	}
	return nil
}

func (f *fakePluginConn) sentCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

// TestPluginRouter_RegisterAndDispatch covers the happy path: plugin
// registers a handler, server dispatches, plugin responds.
func TestPluginRouter_RegisterAndDispatch(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{
		identity: "plugin-test",
		id:       "p1",
		router:   r,
		auto: func(req PluginFrame) PluginFrame {
			var p RPCRequestPayload
			_ = json.Unmarshal(req.Payload, &p)
			result, _ := json.Marshal(map[string]any{
				"echo": string(p.Body),
			})
			respPayload, _ := json.Marshal(RPCResponsePayload{Result: result})
			return PluginFrame{Type: FrameRPCResponse, Payload: respPayload}
		},
	}
	if err := r.Register(conn, RegisterPayload{Handlers: []string{"embed"}}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	body, _ := json.Marshal(map[string]string{"text": "hi"})
	out, err := r.Dispatch(context.Background(), "embed", pluginproto.Identity{}, pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), body)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded["echo"] == "" {
		t.Errorf("echo missing: %v", decoded)
	}
}

// TestPluginRouter_NoHandler returns ErrNoHandler when nothing is
// registered.
func TestPluginRouter_NoHandler(t *testing.T) {
	r := NewPluginRouter()
	_, err := r.Dispatch(context.Background(), "nonexistent", pluginproto.Identity{}, pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), nil)
	if !errors.Is(err, ErrNoHandler) {
		t.Errorf("err = %v, want ErrNoHandler", err)
	}
}

// TestPluginRouter_ExclusiveMode rejects a second registration of the
// same handler by a DIFFERENT identity — the hijack case.
func TestPluginRouter_ExclusiveMode(t *testing.T) {
	r := NewPluginRouter()
	a := &fakePluginConn{id: "p1", identity: "plugin-a", router: r}
	b := &fakePluginConn{id: "p2", identity: "plugin-b", router: r}
	if err := r.Register(a, RegisterPayload{Handlers: []string{"approve"}, Mode: ModeExclusive}); err != nil {
		t.Fatalf("first Register: %v", err)
	}
	if err := r.Register(b, RegisterPayload{Handlers: []string{"approve"}, Mode: ModeExclusive}); err == nil {
		t.Error("exclusive Register by a different identity should have failed")
	}
	if a.closedReason() != "" {
		t.Error("a rejected claim must not disturb the incumbent")
	}
	if got := r.HandlerStats()["approve"]; got != 1 {
		t.Errorf("handler entries = %d, want 1", got)
	}
}

// TestPluginRouter_ExclusiveTakeover: the same identity reconnecting
// (restart, update, local→remote move) replaces the incumbent, whose
// whole session is closed — not just the contested handler — so a
// zombie can't keep event subscriptions alive after losing its handlers.
func TestPluginRouter_ExclusiveTakeover(t *testing.T) {
	r := NewPluginRouter()
	old := &fakePluginConn{id: "old", identity: "plugin-req", router: r}
	if err := r.Register(old, RegisterPayload{Handlers: []string{"req.rows", "req.update"}, Mode: ModeExclusive}); err != nil {
		t.Fatalf("incumbent Register: %v", err)
	}
	niu := &fakePluginConn{id: "new", identity: "plugin-req", router: r,
		auto: func(req PluginFrame) PluginFrame {
			respPayload, _ := json.Marshal(RPCResponsePayload{Result: json.RawMessage(`"from-new"`)})
			return PluginFrame{Type: FrameRPCResponse, Payload: respPayload}
		}}
	if err := r.Register(niu, RegisterPayload{Handlers: []string{"req.rows"}, Mode: ModeExclusive}); err != nil {
		t.Fatalf("takeover Register: %v", err)
	}
	if old.closedReason() == "" {
		t.Error("incumbent must be closed on takeover")
	}
	// Session-level displacement: the uncontested handler is gone too.
	if _, ok := r.HandlerStats()["req.update"]; ok {
		t.Error("displaced connection must lose ALL its handlers, not just the contested one")
	}
	out, err := r.Dispatch(context.Background(), "req.rows", pluginproto.Identity{}, pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), nil)
	if err != nil {
		t.Fatalf("Dispatch after takeover: %v", err)
	}
	if string(out) != `"from-new"` {
		t.Errorf("dispatch went to %s, want the newcomer", out)
	}
	if old.sentCount() != 0 {
		t.Error("no RPC may reach the displaced connection")
	}
}

// TestPluginRouter_RegistrationRequiresIdentity: an unauthenticated
// connection registers nothing, in any mode.
func TestPluginRouter_RegistrationRequiresIdentity(t *testing.T) {
	r := NewPluginRouter()
	for _, mode := range []HandlerMode{ModeExclusive, ModeLoadBalance} {
		anon := &fakePluginConn{id: "anon-" + string(mode), identity: "", router: r}
		if err := r.Register(anon, RegisterPayload{Handlers: []string{"h"}, Mode: mode}); err == nil {
			t.Errorf("%s: anonymous registration must be refused", mode)
		}
	}
	if got := r.HandlerStats()["h"]; got != 0 {
		t.Errorf("handler entries = %d, want 0", got)
	}
}

// Regression: a load-balance newcomer used to skip the exclusive check
// entirely, so any connection could join an exclusive handler (the auth
// plugin's auth.resolve) and later lock the rightful plugin out of it.
func TestPluginRouter_LoadBalanceCannotJoinOtherIdentity(t *testing.T) {
	r := NewPluginRouter()
	auth := &fakePluginConn{id: "auth", identity: "auth-plugin", router: r}
	if err := r.Register(auth, RegisterPayload{Handlers: []string{"auth.resolve"}, Mode: ModeExclusive}); err != nil {
		t.Fatalf("incumbent Register: %v", err)
	}
	intruder := &fakePluginConn{id: "intruder", identity: "wiki-plugin", router: r}
	if err := r.Register(intruder, RegisterPayload{Handlers: []string{"auth.resolve"}}); err == nil {
		t.Fatal("another identity must not join an exclusive handler as load-balance")
	}
	comms := &fakePluginConn{id: "comms", identity: "comms-plugin", router: r}
	if err := r.Register(comms, RegisterPayload{Handlers: []string{"comms.send"}}); err != nil {
		t.Fatalf("comms Register: %v", err)
	}
	if err := r.Register(intruder, RegisterPayload{Handlers: []string{"comms.send"}}); err == nil {
		t.Fatal("another identity must not join a load-balance pool either")
	}
	if got := r.HandlerStats()["auth.resolve"]; got != 1 {
		t.Errorf("auth.resolve entries = %d, want 1", got)
	}
}

// A same-identity load-balance newcomer facing an exclusive incumbent
// takes over, just as an exclusive newcomer would.
func TestPluginRouter_ExclusiveIncumbentDisplacedBySameIdentity(t *testing.T) {
	r := NewPluginRouter()
	old := &fakePluginConn{id: "old", identity: "auth-plugin", router: r}
	if err := r.Register(old, RegisterPayload{Handlers: []string{"auth.resolve"}, Mode: ModeExclusive}); err != nil {
		t.Fatalf("incumbent Register: %v", err)
	}
	niu := &fakePluginConn{id: "new", identity: "auth-plugin", router: r}
	if err := r.Register(niu, RegisterPayload{Handlers: []string{"auth.resolve"}}); err != nil {
		t.Fatalf("same-identity Register: %v", err)
	}
	if old.closedReason() == "" {
		t.Error("the exclusive incumbent must be displaced")
	}
	if got := r.HandlerStats()["auth.resolve"]; got != 1 {
		t.Errorf("auth.resolve entries = %d, want 1", got)
	}
}

// TestPluginRouter_LoadBalance routes to the connection with the
// fewest in-flight requests.
func TestPluginRouter_LoadBalance(t *testing.T) {
	r := NewPluginRouter()
	hot := &fakePluginConn{id: "hot", identity: "plugin-test", router: r}
	cold := &fakePluginConn{id: "cold", identity: "plugin-test", router: r}
	r.Register(hot, RegisterPayload{Handlers: []string{"embed"}})
	r.Register(cold, RegisterPayload{Handlers: []string{"embed"}})
	// Manually pump the "hot" plugin's pending count up.
	{
		r.mu.RLock()
		entries := r.handlers["embed"]
		r.mu.RUnlock()
		for _, e := range entries {
			if e.conn.PluginID() == "hot" {
				e.pending.Add(5)
			}
		}
	}
	// Hold the cold one's reply so dispatch blocks until we choose.
	cold.auto = func(req PluginFrame) PluginFrame {
		respPayload, _ := json.Marshal(RPCResponsePayload{Result: json.RawMessage(`"cold"`)})
		return PluginFrame{Type: FrameRPCResponse, Payload: respPayload}
	}
	out, err := r.Dispatch(context.Background(), "embed", pluginproto.Identity{}, pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), nil)
	if err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	if string(out) != `"cold"` {
		t.Errorf("expected cold to win load balance, got %s", out)
	}
}

// TestPluginRouter_ContextCancel propagates ctx cancellation to the
// waiting Dispatch call.
func TestPluginRouter_ContextCancel(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{id: "p1", identity: "plugin-test", router: r} // no auto-reply
	r.Register(conn, RegisterPayload{Handlers: []string{"slow"}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := r.Dispatch(ctx, "slow", pluginproto.Identity{}, pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), nil)
		done <- err
	}()
	// Wait for the request to be sent.
	waitForCondition(t, time.Second, func() bool { return conn.sentCount() == 1 })
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Dispatch didn't return after cancel")
	}
}

// TestPluginRouter_Unregister drops handler entries.
func TestPluginRouter_Unregister(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{id: "p1", identity: "plugin-test", router: r}
	r.Register(conn, RegisterPayload{Handlers: []string{"embed", "rerank"}})
	if got := r.HandlerStats()["embed"]; got != 1 {
		t.Errorf("embed count after register = %d", got)
	}
	r.Unregister(conn)
	if got := r.HandlerStats()["embed"]; got != 0 {
		t.Errorf("embed count after unregister = %d", got)
	}
}

// TestPluginRouter_ErrorResponse returns a typed PluginRPCError.
func TestPluginRouter_ErrorResponse(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{
		identity: "plugin-test",
		id:       "p1",
		router:   r,
		auto: func(req PluginFrame) PluginFrame {
			errPayload, _ := json.Marshal(RPCErrorPayload{Code: "RATE_LIMIT", Message: "too many"})
			return PluginFrame{Type: FrameRPCError, Payload: errPayload}
		},
	}
	r.Register(conn, RegisterPayload{Handlers: []string{"embed"}})
	_, err := r.Dispatch(context.Background(), "embed", pluginproto.Identity{}, pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), nil)
	var rpcErr *PluginRPCError
	if !errors.As(err, &rpcErr) {
		t.Fatalf("err = %v, want *PluginRPCError", err)
	}
	if rpcErr.Code != "RATE_LIMIT" {
		t.Errorf("Code = %q", rpcErr.Code)
	}
}

func waitForCondition(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("waitForCondition timed out")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// Silence the unused-import warning for sync/atomic since the test
// file doesn't directly reference it; the package builds fine without
// but the editor flags the import as unused if we drop it later when
// editing. Keep the explicit anchor instead.
var _ atomic.Int32

func toolSpec(name, desc string) pluginproto.ToolSpec {
	return pluginproto.ToolSpec{Name: name, Description: desc, InputSchema: json.RawMessage(`{"type":"object"}`)}
}

func TestPluginRouter_ToolLifecycle(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{id: "p1", identity: "plugin-test", router: r}
	if err := r.Register(conn, RegisterPayload{
		Handlers: []string{"search.query", "search.other"},
		Tools:    []pluginproto.ToolSpec{toolSpec("search.query", "finds things")},
	}); err != nil {
		t.Fatal(err)
	}
	tools := r.Tools()
	if len(tools) != 1 || tools[0].Name != "search.query" {
		t.Fatalf("Tools = %+v", tools)
	}
	r.Unregister(conn)
	if len(r.Tools()) != 0 {
		t.Errorf("tools survive detach: %+v", r.Tools())
	}
}

// TestPluginRouter_ToolsCarryHandlerIdentity: each listing carries the
// authenticated identity of the connection holding the handler, and a
// re-registration from the same connection keeps it while updating the spec.
func TestPluginRouter_ToolsCarryHandlerIdentity(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{id: "p1", identity: "plugin-owner", router: r}
	if err := r.Register(conn, RegisterPayload{
		Handlers: []string{"search.query"},
		Tools:    []pluginproto.ToolSpec{toolSpec("search.query", "old")},
	}); err != nil {
		t.Fatal(err)
	}
	got := r.Tools()
	if len(got) != 1 || got[0].Identity != "plugin-owner" || got[0].Name != "search.query" {
		t.Fatalf("Tools = %+v, want one listing with identity plugin-owner", got)
	}
	if err := r.Register(conn, RegisterPayload{
		Handlers: []string{"search.query"},
		Tools:    []pluginproto.ToolSpec{toolSpec("search.query", "new")},
	}); err != nil {
		t.Fatal(err)
	}
	got = r.Tools()
	if len(got) != 1 || got[0].Identity != "plugin-owner" || got[0].Description != "new" {
		t.Fatalf("after re-registration Tools = %+v, want identity kept and spec updated", got)
	}
}

func TestPluginRouter_DarkRegistrationListsNothing(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{id: "p1", identity: "plugin-test", router: r}
	// The websocket layer strips Handlers from a pending or disabled plugin.
	if err := r.Register(conn, RegisterPayload{Tools: []pluginproto.ToolSpec{toolSpec("a.b", "x")}}); err != nil {
		t.Fatal(err)
	}
	if len(r.Tools()) != 0 {
		t.Errorf("dark plugin lists %+v", r.Tools())
	}
}

func TestPluginRouter_ToolRefusals(t *testing.T) {
	cases := []struct {
		name string
		pre  []string
		p    RegisterPayload
		want string
	}{
		{"not a subset", nil, RegisterPayload{Handlers: []string{"a.b"}, Tools: []pluginproto.ToolSpec{toolSpec("a.c", "x")}}, "tool a.c"},
		{"empty description", nil, RegisterPayload{Handlers: []string{"a.b"}, Tools: []pluginproto.ToolSpec{toolSpec("a.b", " ")}}, "tool a.b"},
		{"collides with a handler", []string{"a_b"}, RegisterPayload{Handlers: []string{"a.b"}, Tools: []pluginproto.ToolSpec{toolSpec("a.b", "x")}}, "a_b"},
		{"collides in frame", nil, RegisterPayload{Handlers: []string{"a.b", "a_b"}, Tools: []pluginproto.ToolSpec{toolSpec("a.b", "x")}}, "a_b"},
		{"engine name", nil, RegisterPayload{Handlers: []string{"schema_get"}, Tools: []pluginproto.ToolSpec{toolSpec("schema_get", "x")}}, "schema_get"},
		{"engine name via dot", nil, RegisterPayload{Handlers: []string{"schema.get"}, Tools: []pluginproto.ToolSpec{toolSpec("schema.get", "x")}}, "schema_get"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := NewPluginRouter()
			r.SetReservedToolNames([]string{"schema_get", "query"})
			if len(c.pre) > 0 {
				if err := r.Register(&fakePluginConn{id: "p0", identity: "plugin-test", router: r}, RegisterPayload{Handlers: c.pre}); err != nil {
					t.Fatal(err)
				}
			}
			err := r.Register(&fakePluginConn{id: "p1", identity: "plugin-test", router: r}, c.p)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want mention of %q", err, c.want)
			}
			if len(r.Tools()) != 0 {
				t.Errorf("refused frame listed tools")
			}
		})
	}
}

func TestPluginRouter_ToolLatestWins(t *testing.T) {
	r := NewPluginRouter()
	a := &fakePluginConn{id: "p1", identity: "plugin-test", router: r}
	b := &fakePluginConn{id: "p2", identity: "plugin-test", router: r}
	for _, c := range []struct {
		conn *fakePluginConn
		desc string
	}{{a, "old"}, {b, "new"}} {
		if err := r.Register(c.conn, RegisterPayload{Handlers: []string{"a.b"}, Tools: []pluginproto.ToolSpec{toolSpec("a.b", c.desc)}}); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.Tools(); len(got) != 1 || got[0].Description != "new" {
		t.Fatalf("Tools = %+v, want latest", got)
	}
	r.Unregister(b)
	if got := r.Tools(); len(got) != 1 || got[0].Description != "old" {
		t.Fatalf("after detach Tools = %+v, want old", got)
	}
}

// TestPluginRouter_DispatchMintsCallerToken: a minter on the context is
// called with the chosen plugin's identity and its token rides the frame;
// without a minter, or when it fails, the frame carries none and the call
// still goes through.
func TestPluginRouter_DispatchMintsCallerToken(t *testing.T) {
	r := NewPluginRouter()
	var gotPayload json.RawMessage
	var mu sync.Mutex
	conn := &fakePluginConn{
		identity: "plugin-chat",
		id:       "p1",
		router:   r,
		auto: func(req PluginFrame) PluginFrame {
			mu.Lock()
			gotPayload = req.Payload
			mu.Unlock()
			respPayload, _ := json.Marshal(RPCResponsePayload{Result: json.RawMessage(`{}`)})
			return PluginFrame{Type: FrameRPCResponse, Payload: respPayload}
		},
	}
	if err := r.Register(conn, RegisterPayload{Handlers: []string{"send"}}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	dispatch := func(ctx context.Context) map[string]json.RawMessage {
		t.Helper()
		if _, err := r.Dispatch(ctx, "send", pluginproto.Identity{UserID: "u1"}, pluginproto.UnlimitedQuota(), pluginproto.UnlimitedQuota(), json.RawMessage(`{}`)); err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(gotPayload, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}

	var minted string
	ctx := withDelegation(context.Background(), func(pluginIdentity string) (string, error) {
		minted = pluginIdentity
		return "delegated-token", nil
	})
	if got := string(dispatch(ctx)["caller_token"]); got != `"delegated-token"` {
		t.Errorf("caller_token = %s, want the minted token", got)
	}
	if minted != "plugin-chat" {
		t.Errorf("minter saw identity %q, want plugin-chat", minted)
	}

	if _, ok := dispatch(context.Background())["caller_token"]; ok {
		t.Error("caller_token present without a minter")
	}

	failing := withDelegation(context.Background(), func(string) (string, error) { return "", errors.New("boom") })
	if _, ok := dispatch(failing)["caller_token"]; ok {
		t.Error("caller_token present after a mint error")
	}
}
