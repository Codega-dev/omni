package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"example.com/omni/internal/auth"
	"example.com/omni/internal/ratelimit"
)

func TestPluginHTTPHandler_HappyPath(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{
		identity: "plugin-test",
		id:       "p1",
		router:   r,
		auto: func(req PluginFrame) PluginFrame {
			var p RPCRequestPayload
			_ = json.Unmarshal(req.Payload, &p)
			result, _ := json.Marshal(map[string]any{"got": string(p.Body)})
			respPayload, _ := json.Marshal(RPCResponsePayload{Result: result})
			return PluginFrame{Type: FrameRPCResponse, Payload: respPayload}
		},
	}
	r.Register(conn, RegisterPayload{Handlers: []string{"embed"}})
	h := NewPluginHTTPHandler(r)
	srv := httptest.NewServer(h)
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/plugin/embed", "application/json", strings.NewReader(`{"text":"hi"}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status=%d body=%s", resp.StatusCode, body)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "hi") {
		t.Errorf("response missing echo: %s", body)
	}
}

func TestPluginHTTPHandler_NoPlugin503(t *testing.T) {
	r := NewPluginRouter()
	h := NewPluginHTTPHandler(r)
	srv := httptest.NewServer(h)
	defer srv.Close()
	resp, _ := http.Post(srv.URL+"/plugin/embed", "application/json", strings.NewReader(`{}`))
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", resp.StatusCode)
	}
}

func TestPluginHTTPHandler_PluginErrorIs502(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{
		identity: "plugin-test",
		id:       "p1",
		router:   r,
		auto: func(req PluginFrame) PluginFrame {
			errPayload, _ := json.Marshal(RPCErrorPayload{Code: "BAD_INPUT", Message: "bad"})
			return PluginFrame{Type: FrameRPCError, Payload: errPayload}
		},
	}
	r.Register(conn, RegisterPayload{Handlers: []string{"embed"}})
	srv := httptest.NewServer(NewPluginHTTPHandler(r))
	defer srv.Close()
	resp, _ := http.Post(srv.URL+"/plugin/embed", "application/json", strings.NewReader(`{}`))
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "BAD_INPUT") {
		t.Errorf("body missing code: %s", body)
	}
}

// TestPluginHTTPHandler_401MeansNothingRan: behind the authenticator a 401 is a
// refused credential and the plugin was not called; whatever the plugin answers
// has another status. The SDK sends a call again on a 401 because of this
// (plugin.Client.HTTPClient).
func TestPluginHTTPHandler_401MeansNothingRan(t *testing.T) {
	ran := 0
	r := NewPluginRouter()
	conn := &fakePluginConn{identity: "plugin-test", id: "p1", router: r, auto: func(PluginFrame) PluginFrame {
		ran++
		payload, _ := json.Marshal(RPCErrorPayload{Code: "401", Message: "auth: unrecognised API key"})
		return PluginFrame{Type: FrameRPCError, Payload: payload}
	}}
	r.Register(conn, RegisterPayload{Handlers: []string{"embed"}})
	keys := func(_ context.Context, key string) (auth.User, error) {
		if key == "good" {
			return auth.User{ID: "u", Kind: "plugin"}, nil
		}
		return auth.User{}, errors.New("auth: unrecognised API key")
	}
	srv := httptest.NewServer(auth.NewAuthenticator(auth.NewIssuer([]byte("s"), time.Hour), nil, keys).
		MiddlewareFor(auth.DelegatedAudience)(NewPluginHTTPHandler(r)))
	defer srv.Close()
	for key, want := range map[string]struct{ status, ran int }{"forgotten": {http.StatusUnauthorized, 0}, "good": {http.StatusBadGateway, 1}} {
		ran = 0
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/plugin/embed", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want.status || ran != want.ran {
			t.Errorf("%s key: status %d, ran %d times; want %+v", key, resp.StatusCode, ran, want)
		}
	}
}

func TestPluginHTTPHandler_MethodNotPOST(t *testing.T) {
	srv := httptest.NewServer(NewPluginHTTPHandler(NewPluginRouter()))
	defer srv.Close()
	resp, _ := http.Get(srv.URL + "/plugin/embed")
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", resp.StatusCode)
	}
}

func TestPluginHTTPHandler_TimeoutIs504(t *testing.T) {
	// The cost here is a real handler timeout; the router, connection and
	// server are all local to the test and no package-level state is
	// touched, so it overlaps with the other parallel tests.
	t.Parallel()
	r := NewPluginRouter()
	// Plugin connects but never replies; the request should hit the
	// timeout and the HTTP shim returns 504.
	conn := &fakePluginConn{id: "p1", identity: "plugin-test", router: r}
	r.Register(conn, RegisterPayload{Handlers: []string{"slow"}})
	h := NewPluginHTTPHandler(r)
	h.Timeout = 100 * time.Millisecond
	srv := httptest.NewServer(h)
	defer srv.Close()
	resp, _ := http.Post(srv.URL+"/plugin/slow", "application/json", strings.NewReader(`{}`))
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504", resp.StatusCode)
	}
}

// TestPluginHTTPHandler_PerHandlerTimeoutOverride is the review.ask shape: a
// plugin that answers past the default budget still succeeds when its handler
// names a longer wait, while an unnamed handler under the same plugin keeps
// the default and still times out.
func TestPluginHTTPHandler_PerHandlerTimeoutOverride(t *testing.T) {
	// Same as TestPluginHTTPHandler_TimeoutIs504: its own router, connection
	// and server, no package-level state.
	t.Parallel()
	r := NewPluginRouter()
	conn := &fakePluginConn{
		identity: "plugin-test",
		id:       "p1",
		router:   r,
		auto: func(req PluginFrame) PluginFrame {
			time.Sleep(150 * time.Millisecond)
			result, _ := json.Marshal(map[string]any{"ok": true})
			respPayload, _ := json.Marshal(RPCResponsePayload{Result: result})
			return PluginFrame{Type: FrameRPCResponse, Payload: respPayload}
		},
	}
	r.Register(conn, RegisterPayload{Handlers: []string{"slow", "fast"}})
	h := NewPluginHTTPHandler(r)
	h.Timeout = 50 * time.Millisecond
	h.Timeouts = map[string]time.Duration{"slow": 5 * time.Second}
	srv := httptest.NewServer(h)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/plugin/slow", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST slow: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("slow status = %d, want 200 (override covers the 150ms reply)", resp.StatusCode)
	} else if !strings.Contains(string(body), "ok") {
		t.Errorf("slow response missing result: %s", body)
	}

	resp2, err := http.Post(srv.URL+"/plugin/fast", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST fast: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusGatewayTimeout {
		t.Errorf("fast status = %d, want 504 (default budget still applies)", resp2.StatusCode)
	}
}

// Regression: the proxy relayed any handler name to any authenticated
// client, so a signed-in user could call auth.resolve with a forged
// "verified" identity and link it to someone else's account.
func TestPluginHTTPHandler_ServerOnlyPrefixIs404(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{id: "auth", identity: "auth-plugin", router: r}
	r.Register(conn, RegisterPayload{Handlers: []string{"auth.resolve"}})
	h := NewPluginHTTPHandler(r)
	h.ServerOnlyPrefixes = []string{"auth."}
	srv := httptest.NewServer(h)
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/plugin/auth.resolve", "application/json",
		strings.NewReader(`{"provider":"email","subject":"me","email":"victim@example.com","verified":true}`))
	if err != nil {
		t.Fatalf("POST: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if n := conn.sentCount(); n != 0 {
		t.Fatalf("%d frames reached the plugin, want none", n)
	}
}

// TestPluginHTTPHandler_InvokeGate pins the handler-invocation resource: a
// caller without invoke on handler:<name> is refused with 403 naming the
// handler, and the plugin never sees the call; a caller with the grant goes
// through. Server-only prefixes still answer 404 even when authorized.
func TestPluginHTTPHandler_InvokeGate(t *testing.T) {
	serve := func(authorize func(ctx context.Context, action, resource string) error, serverOnly bool) (*httptest.Server, *fakePluginConn) {
		r := NewPluginRouter()
		conn := &fakePluginConn{
			identity: "plugin-test",
			id:       "p1",
			router:   r,
			auto: func(req PluginFrame) PluginFrame {
				result, _ := json.Marshal(map[string]any{"ok": true})
				respPayload, _ := json.Marshal(RPCResponsePayload{Result: result})
				return PluginFrame{Type: FrameRPCResponse, Payload: respPayload}
			},
		}
		r.Register(conn, RegisterPayload{Handlers: []string{"git.read"}})
		h := NewPluginHTTPHandler(r)
		h.Authorize = authorize
		if serverOnly {
			h.ServerOnlyPrefixes = []string{"git."}
		}
		return httptest.NewServer(h), conn
	}
	deny := func(ctx context.Context, action, resource string) error {
		if action != "invoke" || resource != "handler:git.read" {
			t.Errorf("Authorize(%q, %q), want (invoke, handler:git.read)", action, resource)
		}
		return context.DeadlineExceeded
	}
	allow := func(ctx context.Context, action, resource string) error { return nil }

	srv, conn := serve(deny, false)
	defer srv.Close()
	resp, _ := http.Post(srv.URL+"/plugin/git.read", "application/json", strings.NewReader(`{}`))
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("denied caller: status = %d, want 403", resp.StatusCode)
	}
	if n := conn.sentCount(); n != 0 {
		t.Errorf("%d frames reached the plugin on a denied call, want none", n)
	}

	srv2, _ := serve(allow, false)
	defer srv2.Close()
	resp2, _ := http.Post(srv2.URL+"/plugin/git.read", "application/json", strings.NewReader(`{}`))
	body, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Errorf("granted caller: status = %d, want 200 (body %s)", resp2.StatusCode, body)
	}

	// Server-only still wins over an allow.
	srv3, conn3 := serve(allow, true)
	defer srv3.Close()
	resp3, _ := http.Post(srv3.URL+"/plugin/git.read", "application/json", strings.NewReader(`{}`))
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusNotFound {
		t.Errorf("server-only with grant: status = %d, want 404", resp3.StatusCode)
	}
	if n := conn3.sentCount(); n != 0 {
		t.Errorf("%d frames reached the plugin on a server-only call, want none", n)
	}
}

// TestPluginHTTPHandler_CallAgreesWithServeHTTP proves the two entrances
// share one relay: every error class Call types maps to the status
// ServeHTTP answers, and a success returns the same bytes.
func TestPluginHTTPHandler_CallAgreesWithServeHTTP(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{id: "p1", identity: "plugin-test", router: r, auto: func(req PluginFrame) PluginFrame {
		var rp RPCRequestPayload
		_ = json.Unmarshal(req.Payload, &rp)
		if rp.Handler == "bad" {
			p, _ := json.Marshal(RPCErrorPayload{Code: "NOT_ALLOWED", Message: "no"})
			return PluginFrame{Type: FrameRPCError, Payload: p}
		}
		p, _ := json.Marshal(RPCResponsePayload{Result: json.RawMessage(`{"ok":true}`)})
		return PluginFrame{Type: FrameRPCResponse, Payload: p}
	}}
	r.Register(conn, RegisterPayload{Handlers: []string{"good", "bad", "auth.resolve", "forbidden", "slow"}})
	slowConn := &fakePluginConn{id: "p2", identity: "plugin-test", router: r}
	r.Register(slowConn, RegisterPayload{Handlers: []string{"slow"}})
	h := NewPluginHTTPHandler(r)
	h.Timeout = 50 * time.Millisecond
	h.ServerOnlyPrefixes = []string{"auth."}
	h.Authorize = func(_ context.Context, _, res string) error {
		if res == "handler:forbidden" {
			return context.Canceled
		}
		return nil
	}
	cases := []struct {
		handler string
		status  int
		check   func(error) bool
	}{
		{"good", 200, func(e error) bool { return e == nil }},
		{"bad", 502, func(e error) bool { var re *PluginRPCError; return errors.As(e, &re) && re.Code == "NOT_ALLOWED" }},
		{"auth.resolve", 404, func(e error) bool { return errors.Is(e, ErrServerOnly) }},
		{"forbidden", 403, func(e error) bool { return errors.Is(e, ErrNotAuthorized) }},
		{"missing", 503, func(e error) bool { return errors.Is(e, ErrNoHandler) }},
	}
	for _, c := range cases {
		out, err := h.Call(context.Background(), c.handler, []byte(`{}`))
		if !c.check(err) {
			t.Errorf("%s: Call err = %v", c.handler, err)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/plugin/"+c.handler, strings.NewReader(`{}`)))
		if rec.Code != c.status {
			t.Errorf("%s: ServeHTTP status = %d, want %d", c.handler, rec.Code, c.status)
		}
		if err == nil && string(out) != strings.TrimSpace(rec.Body.String()) {
			t.Errorf("%s: Call %q vs ServeHTTP %q", c.handler, out, rec.Body.String())
		}
	}
}

func TestPluginHTTPHandler_CallTimeout(t *testing.T) {
	r := NewPluginRouter()
	r.Register(&fakePluginConn{id: "p1", identity: "plugin-test", router: r}, RegisterPayload{Handlers: []string{"slow"}})
	h := NewPluginHTTPHandler(r)
	h.Timeout = 50 * time.Millisecond
	if _, err := h.Call(context.Background(), "slow", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/plugin/slow", strings.NewReader(`{}`)))
	if rec.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504", rec.Code)
	}
}

// TestPluginHTTPHandler_DelegatesOnlyPeople: Call has Dispatch mint a caller
// token for a human or service caller, naming the plugin it picked; plugin callers, the
// operator token and unauthenticated calls carry none, and a Delegate error
// still relays the call.
func TestPluginHTTPHandler_DelegatesOnlyPeople(t *testing.T) {
	r := NewPluginRouter()
	tokens := make(chan string, 1)
	conn := &fakePluginConn{id: "p1", identity: "plugin-chat", router: r, auto: func(req PluginFrame) PluginFrame {
		var rp RPCRequestPayload
		_ = json.Unmarshal(req.Payload, &rp)
		tokens <- rp.CallerToken
		p, _ := json.Marshal(RPCResponsePayload{Result: json.RawMessage(`{}`)})
		return PluginFrame{Type: FrameRPCResponse, Payload: p}
	}}
	r.Register(conn, RegisterPayload{Handlers: []string{"send"}})
	h := NewPluginHTTPHandler(r)
	var sawCaller auth.User
	var sawPlugin string
	var mintErr error
	h.Delegate = func(_ context.Context, caller auth.User, pluginIdentity string) (string, error) {
		sawCaller, sawPlugin = caller, pluginIdentity
		if mintErr != nil {
			return "", mintErr
		}
		return "tok-" + caller.ID, nil
	}
	call := func(ctx context.Context) string {
		t.Helper()
		if _, err := h.Call(ctx, "send", []byte(`{}`)); err != nil {
			t.Fatalf("Call: %v", err)
		}
		return <-tokens
	}

	human := auth.User{ID: "u1", Kind: "human", PermissionVersion: 2}
	if got := call(auth.WithUser(context.Background(), human)); got != "tok-u1" {
		t.Errorf("human caller: token %q, want tok-u1", got)
	}
	if sawCaller != human || sawPlugin != "plugin-chat" {
		t.Errorf("Delegate saw caller %+v plugin %q", sawCaller, sawPlugin)
	}

	service := auth.User{ID: "s1", Kind: "service", PermissionVersion: 1}
	if got := call(auth.WithUser(context.Background(), service)); got != "tok-s1" {
		t.Errorf("service caller: token %q, want tok-s1", got)
	}
	if sawCaller != service || sawPlugin != "plugin-chat" {
		t.Errorf("Delegate saw caller %+v plugin %q", sawCaller, sawPlugin)
	}

	for name, ctx := range map[string]context.Context{
		"plugin caller":   auth.WithUser(context.Background(), auth.User{ID: "p9", Kind: "plugin"}),
		"unauthenticated": context.Background(),
	} {
		if got := call(ctx); got != "" {
			t.Errorf("%s: token %q, want none", name, got)
		}
	}

	// An operator is an ordinary identified human: delegable like anyone.
	if got := call(operatorCtx()); got != "tok-u-operator" {
		t.Errorf("operator caller: token %q, want tok-u-op", got)
	}

	mintErr = errors.New("boom")
	if got := call(auth.WithUser(context.Background(), human)); got != "" {
		t.Errorf("mint error: token %q, want none", got)
	}
}

func TestPluginHTTPHandler_CallExcludesDispatchWait(t *testing.T) {
	r := NewPluginRouter()
	conn := &fakePluginConn{id: "p1", identity: "plugin-test", router: r, auto: func(req PluginFrame) PluginFrame {
		var rp RPCRequestPayload
		_ = json.Unmarshal(req.Payload, &rp)
		time.Sleep(60 * time.Millisecond)
		if rp.Handler == "bad" {
			p, _ := json.Marshal(RPCErrorPayload{Code: "BAD_INPUT", Message: "bad"})
			return PluginFrame{Type: FrameRPCError, Payload: p}
		}
		p, _ := json.Marshal(RPCResponsePayload{Result: json.RawMessage(`{"ok":true}`)})
		return PluginFrame{Type: FrameRPCResponse, Payload: p}
	}}
	r.Register(conn, RegisterPayload{Handlers: []string{"good", "bad"}})
	h := NewPluginHTTPHandler(r)

	ctx := ratelimit.WithMeter(context.Background())
	if _, err := h.Call(ctx, "good", []byte(`{}`)); err != nil {
		t.Fatalf("Call good: %v", err)
	}
	if got := ratelimit.Excluded(ctx); got < 50*time.Millisecond {
		t.Errorf("Excluded after good = %v, want >= 50ms", got)
	}

	ctx2 := ratelimit.WithMeter(context.Background())
	if _, err := h.Call(ctx2, "bad", []byte(`{}`)); err == nil {
		t.Fatal("Call bad: want error, got nil")
	}
	if got := ratelimit.Excluded(ctx2); got < 50*time.Millisecond {
		t.Errorf("Excluded after bad = %v, want >= 50ms", got)
	}
}
