package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"example.com/omni/internal/pluginproto"
)

// TestIdentityFromContext_ReExport confirms the plugin package's
// IdentityFromContext reads what the SDK attached via the shared
// pluginproto helper — a handler author uses only the plugin package.
func TestIdentityFromContext_ReExport(t *testing.T) {
	ctx := pluginproto.WithIdentity(context.Background(),
		Identity{UserID: "u1", Email: "ada@x", GroupIDs: []string{"g1"}, Kind: "human"})
	id, ok := IdentityFromContext(ctx)
	if !ok {
		t.Fatal("IdentityFromContext: not present")
	}
	if id.UserID != "u1" || id.Email != "ada@x" || len(id.GroupIDs) != 1 || id.Kind != "human" {
		t.Errorf("identity = %+v", id)
	}
	// Absent envelope → ok == false.
	if _, ok := IdentityFromContext(context.Background()); ok {
		t.Error("bare context should report no identity")
	}
}

// TestHandlerConn_Mode covers the registration-mode plumbing the git
// plugin needs (exclusive ownership of a stateful handler).
func TestHandlerConn_Mode(t *testing.T) {
	hc := &HandlerConn{}
	if hc.mode != "" {
		t.Errorf("default mode = %q, want empty", hc.mode)
	}
	hc.SetMode(ModeExclusive)
	if hc.mode != "exclusive" {
		t.Errorf("mode = %q, want exclusive", hc.mode)
	}
}

// TestHandlerConn_HealthExtra pins the GPU payload seam: the setter
// stores the provider, and the wire shape carries per-card readings
// under "gpus" while omitting the field entirely when no cards report.
func TestHandlerConn_HealthExtra(t *testing.T) {
	hc := &HandlerConn{}
	if hc.healthExtra != nil {
		t.Fatal("default healthExtra set")
	}
	called := false
	hc.SetHealthExtra(func() []GPUHealth {
		called = true
		return []GPUHealth{{Name: "rtx_5060_ti", UtilPct: 94}}
	})
	if hc.healthExtra == nil {
		t.Fatal("SetHealthExtra stored nothing")
	}
	got := hc.healthExtra()
	if !called || len(got) != 1 || got[0].Name != "rtx_5060_ti" {
		t.Fatalf("provider = %+v", got)
	}

	raw, err := json.Marshal(pluginproto.Heartbeat{GPUs: got})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"gpus":[{"name":"rtx_5060_ti"`) {
		t.Errorf("wire shape = %s", raw)
	}
	raw, err = json.Marshal(pluginproto.Heartbeat{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "gpus") {
		t.Errorf("empty payload carries gpus: %s", raw)
	}
}

func TestPlugin_HandleRegisters(t *testing.T) {
	p := &Plugin{}
	p.Handle("embed", func(ctx context.Context, body []byte) ([]byte, error) {
		return body, nil
	})
	p.Handle("rerank", func(ctx context.Context, body []byte) ([]byte, error) {
		return nil, nil
	})
	if got := p.HandlerCount(); got != 2 {
		t.Errorf("HandlerCount = %d, want 2", got)
	}
	names := p.handlerNames()
	if len(names) != 2 {
		t.Errorf("handlerNames = %v", names)
	}
}

// TestPlugin_HandleIgnoresEmpty confirms a nil handler or empty name
// doesn't poison the map.
func TestPlugin_HandleIgnoresEmpty(t *testing.T) {
	p := &Plugin{}
	p.Handle("", func(ctx context.Context, body []byte) ([]byte, error) { return nil, nil })
	p.Handle("x", nil)
	if got := p.HandlerCount(); got != 0 {
		t.Errorf("HandlerCount = %d, want 0 — empty registrations should drop", got)
	}
}

// TestPlugin_HandleReplaces confirms re-registering a handler swaps
// the function rather than duplicating.
func TestPlugin_HandleReplaces(t *testing.T) {
	p := &Plugin{}
	p.Handle("h", func(ctx context.Context, body []byte) ([]byte, error) { return []byte("v1"), nil })
	p.Handle("h", func(ctx context.Context, body []byte) ([]byte, error) { return []byte("v2"), nil })
	if got := p.HandlerCount(); got != 1 {
		t.Errorf("HandlerCount = %d, want 1 after replace", got)
	}
	p.mu.Lock()
	fn := p.handleFns["h"]
	p.mu.Unlock()
	body, _ := fn(context.Background(), nil)
	if string(body) != "v2" {
		t.Errorf("replacement returned %q, want v2", body)
	}
}

// TestHandlerConn_SetHandlersCopies confirms SetHandlers takes its own
// snapshot — mutating the source after the call doesn't affect the
// HandlerConn's table.
func TestHandlerConn_SetHandlersCopies(t *testing.T) {
	hc := &HandlerConn{}
	src := map[string]HandleFunc{
		"a": func(ctx context.Context, body []byte) ([]byte, error) { return nil, nil },
	}
	hc.SetHandlers(src)
	delete(src, "a")
	hc.mu.Lock()
	if _, ok := hc.handlers["a"]; !ok {
		t.Errorf("HandlerConn dropped handler when src was mutated")
	}
	hc.mu.Unlock()
}

// TestPermissions_RoundTrip pins the manifest path: permissions.txt
// parses to grants, SetPermissions stores them, and the register frame
// carries them verbatim.
func TestPermissions_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	body := "# comment line\nread tickets\nwrite ticketcomments\ninvoke handler:accounting.close_period\n"
	if err := os.WriteFile(dir+"/permissions.txt", []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	grants, err := PermissionsFromDir(dir)
	if err != nil {
		t.Fatalf("PermissionsFromDir: %v", err)
	}
	if len(grants) != 3 {
		t.Fatalf("grants = %+v, want 3", grants)
	}
	if grants[0] != (Grant{Action: "read", Resource: "tickets"}) {
		t.Errorf("grants[0] = %+v", grants[0])
	}
	if grants[2] != (Grant{Action: "invoke", Resource: "handler:accounting.close_period"}) {
		t.Errorf("grants[2] = %+v", grants[2])
	}
	// Absent file = empty manifest, not an error.
	if got, err := PermissionsFromDir(t.TempDir()); err != nil || len(got) != 0 {
		t.Errorf("absent manifest = %v, %v; want empty, nil", got, err)
	}
	// Malformed line errors.
	if _, err := ParsePermissions([]byte("read\n")); err == nil {
		t.Error("ParsePermissions(single word) = nil, want an error")
	}

	hc := &HandlerConn{}
	hc.SetPermissions(grants)
	if len(hc.permissions) != 3 {
		t.Fatalf("HandlerConn stored %d grants, want 3", len(hc.permissions))
	}
	// Register frame round-trip through the engine payload shape.
	raw, _ := json.Marshal(map[string]any{"handlers": []string{"a"}, "permissions": hc.permissions})
	var decoded struct {
		Permissions []Grant `json:"permissions"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Permissions) != 3 || decoded.Permissions[1].Resource != "ticketcomments" {
		t.Errorf("round-trip = %+v", decoded.Permissions)
	}
	if !strings.Contains(string(raw), `"action":"invoke"`) {
		t.Errorf("wire shape missing invoke grant: %s", raw)
	}
}

// stubRegisterServer speaks the server side of the registration dance
// over hijacked raw WebSocket connections: handshake, connection_init
// / ack, then per connection it reads one register_handlers frame,
// stamps regs, and runs script (which sends its frames via send). The
// connection is then held until the client goes away, so reconnects
// arrive as new connections. regs is buffered; script must not call
// t.FailNow (it runs off the test goroutine).
func stubRegisterServer(t *testing.T, script func(connNum int, send func(wsMessage)), regs chan time.Time) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	conns := 0
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\nConnection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + wsAcceptKey(r.Header.Get("Sec-WebSocket-Key")) + "\r\n\r\n"))
		mu.Lock()
		conns++
		n := conns
		mu.Unlock()
		rd := bufio.NewReader(conn)
		recv := func() wsMessage {
			_, _, p, err := readFrame(rd)
			if err != nil {
				return wsMessage{}
			}
			var m wsMessage
			_ = json.Unmarshal(p, &m)
			return m
		}
		send := func(m wsMessage) {
			b, _ := json.Marshal(m)
			_ = writeFrame(conn, opText, b, false)
		}
		if m := recv(); m.Type != "connection_init" {
			conn.Close()
			return
		}
		send(wsMessage{Type: "connection_ack"})
		if m := recv(); m.Type != "register_handlers" {
			conn.Close()
			return
		}
		regs <- time.Now()
		script(n, send)
		// Hold until the client goes away (reattach/shutdown/ctx).
		for {
			if _, _, _, err := readFrame(rd); err != nil {
				conn.Close()
				return
			}
		}
	}))
}

// TestHandlerConn_Run_ReattachesImmediately pins the non-terminal
// reattach: a reattach frame produces a second register_handlers
// within one second, and Run keeps going.
func TestHandlerConn_Run_ReattachesImmediately(t *testing.T) {
	regs := make(chan time.Time, 4)
	var mu sync.Mutex
	var reattachAt time.Time
	srv := stubRegisterServer(t, func(n int, send func(wsMessage)) {
		send(wsMessage{Type: "registered", Payload: json.RawMessage(`{"pluginId":"p1","attached":true}`)})
		if n == 1 {
			send(wsMessage{Type: "reattach", Payload: json.RawMessage(`{"reason":"verdict changed"}`)})
			mu.Lock()
			reattachAt = time.Now()
			mu.Unlock()
		}
	}, regs)
	defer srv.Close()

	hc := &HandlerConn{endpoint: srv.URL}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- hc.Run(ctx) }()

	select {
	case <-regs:
	case <-time.After(5 * time.Second):
		t.Fatal("first register_handlers never arrived")
	}
	var second time.Time
	select {
	case second = <-regs:
	case <-time.After(5 * time.Second):
		t.Fatal("second register_handlers never arrived after reattach")
	}
	mu.Lock()
	sent := reattachAt
	mu.Unlock()
	if second.Sub(sent) >= time.Second {
		t.Errorf("second register took %v after reattach, want < 1s", second.Sub(sent))
	}
	select {
	case err := <-done:
		t.Fatalf("Run returned %v after reattach, want it to keep running", err)
	case <-time.After(200 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// TestHandlerConn_Run_StaysUpWhileDark pins the dark ack: an ack with
// attached:false does not end Run.
func TestHandlerConn_Run_StaysUpWhileDark(t *testing.T) {
	regs := make(chan time.Time, 4)
	srv := stubRegisterServer(t, func(n int, send func(wsMessage)) {
		send(wsMessage{Type: "registered", Payload: json.RawMessage(`{"pluginId":"p1","attached":false,"reason":"disabled"}`)})
	}, regs)
	defer srv.Close()

	hc := &HandlerConn{endpoint: srv.URL}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- hc.Run(ctx) }()

	select {
	case <-regs:
	case <-time.After(5 * time.Second):
		t.Fatal("register_handlers never arrived")
	}
	select {
	case err := <-done:
		t.Fatalf("Run returned %v on a dark ack, want it to stay up", err)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Run after cancel = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
}

// TestHandlerConn_Run_ToolRefusalAckIsNotRejection pins that the dark ack
// the server sends for a refused tool spec ends Run with neither
// ErrRegistrationRejected nor any other error.
func TestHandlerConn_Run_ToolRefusalAckIsNotRejection(t *testing.T) {
	regs := make(chan time.Time, 4)
	srv := stubRegisterServer(t, func(n int, send func(wsMessage)) {
		send(wsMessage{Type: "registered", Payload: json.RawMessage(`{"pluginId":"p1","attached":false,"reason":"tool a.b: description is empty"}`)})
	}, regs)
	defer srv.Close()

	hc := &HandlerConn{endpoint: srv.URL}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- hc.Run(ctx) }()

	select {
	case <-regs:
	case <-time.After(5 * time.Second):
		t.Fatal("register_handlers never arrived")
	}
	select {
	case err := <-done:
		t.Fatalf("Run returned %v (rejected=%v) on a tool-refusal ack", err, errors.Is(err, ErrRegistrationRejected))
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	<-done
}

// TestHandlerConn_Run_ShutdownStillTerminal pins the terminal path:
// shutdown still ends Run with ErrShutdown.
func TestHandlerConn_Run_ShutdownStillTerminal(t *testing.T) {
	regs := make(chan time.Time, 4)
	srv := stubRegisterServer(t, func(n int, send func(wsMessage)) {
		send(wsMessage{Type: "registered", Payload: json.RawMessage(`{"pluginId":"p1","attached":true}`)})
		send(wsMessage{Type: "shutdown", Payload: json.RawMessage(`{"reason":"killed by operator"}`)})
	}, regs)
	defer srv.Close()

	hc := &HandlerConn{endpoint: srv.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := hc.Run(ctx); !errors.Is(err, ErrShutdown) {
		t.Fatalf("Run = %v, want ErrShutdown", err)
	}
}

// TestHandlerConn_CredentialsFrameSwapsKey pins the rotation landing:
// a credentials frame on the registration connection swaps the key
// the next request sends and rewrites the credentials file for the
// next process start.
func TestHandlerConn_CredentialsFrameSwapsKey(t *testing.T) {
	var lastAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"data": null}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	c, err := NewClient(Credentials{Endpoint: srv.URL, APIKey: "old-key", stateDir: dir})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := writeCredentials(dir, Credentials{Endpoint: srv.URL, APIKey: "old-key"}); err != nil {
		t.Fatalf("seed credentials file: %v", err)
	}

	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	go func() {
		defer serverEnd.Close()
		r := bufio.NewReader(serverEnd)
		recv := func() wsMessage {
			_, _, p, err := readFrame(r)
			if err != nil {
				return wsMessage{}
			}
			var m wsMessage
			_ = json.Unmarshal(p, &m)
			return m
		}
		send := func(m wsMessage) {
			b, _ := json.Marshal(m)
			_ = writeFrame(serverEnd, opText, b, false)
		}
		if m := recv(); m.Type != "connection_init" {
			return
		}
		send(wsMessage{Type: "connection_ack"})
		if m := recv(); m.Type != "register_handlers" {
			return
		}
		send(wsMessage{Type: "registered", Payload: json.RawMessage(`{"pluginId":"p1","attached":true}`)})
		send(wsMessage{Type: "credentials", Payload: json.RawMessage(`{"api_key":"new-key-2","expires_at":"2030-01-01T00:00:00Z"}`)})
	}()

	hc := NewHandlerConn(c)
	done := make(chan error, 1)
	go func() { done <- hc.pump(context.Background(), &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)}) }()

	deadline := time.Now().Add(2 * time.Second)
	for c.APIKey() != "new-key-2" && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if c.APIKey() != "new-key-2" {
		t.Fatalf("APIKey = %q after credentials frame, want new-key-2", c.APIKey())
	}
	if _, err := c.Execute(context.Background(), `{ x }`, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if lastAuth != "Bearer new-key-2" {
		t.Errorf("Authorization = %q, want Bearer new-key-2", lastAuth)
	}
	data, err := os.ReadFile(filepath.Join(dir, credentialsFileName))
	if err != nil {
		t.Fatalf("credentials file: %v", err)
	}
	var f credentialsFile
	if err := json.Unmarshal(data, &f); err != nil || f.APIKey != "new-key-2" {
		t.Errorf("rewritten file = %s, err = %v; want api_key new-key-2", data, err)
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("pump did not return after the server went away")
	}
}

// TestHandlerConn_Pump_ReattachIsNonTerminal pins the pump half: a
// reattach frame surfaces as the internal reattach signal, not a
// terminal error.
func TestHandlerConn_Pump_ReattachIsNonTerminal(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	go func() {
		defer serverEnd.Close()
		r := bufio.NewReader(serverEnd)
		recv := func() wsMessage {
			_, _, p, err := readFrame(r)
			if err != nil {
				return wsMessage{}
			}
			var m wsMessage
			_ = json.Unmarshal(p, &m)
			return m
		}
		send := func(m wsMessage) {
			b, _ := json.Marshal(m)
			_ = writeFrame(serverEnd, opText, b, false)
		}
		if m := recv(); m.Type != "connection_init" {
			return
		}
		send(wsMessage{Type: "connection_ack"})
		if m := recv(); m.Type != "register_handlers" {
			return
		}
		send(wsMessage{Type: "registered", Payload: json.RawMessage(`{"pluginId":"p1","attached":true}`)})
		send(wsMessage{Type: "reattach", Payload: json.RawMessage(`{"reason":"x"}`)})
	}()
	hc := &HandlerConn{endpoint: "http://x"}
	err := hc.pump(context.Background(), &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)})
	if !errors.Is(err, errReattach) {
		t.Fatalf("pump = %v, want the internal reattach signal", err)
	}
	if errors.Is(err, ErrShutdown) || errors.Is(err, ErrReplaced) || errors.Is(err, ErrRegistrationRejected) {
		t.Errorf("reattach must not be terminal: %v", err)
	}
}

func TestPlugin_ToolRegistersHandlerAndSpec(t *testing.T) {
	p := &Plugin{}
	p.Handle("plain", func(ctx context.Context, body []byte) ([]byte, error) { return nil, nil })
	p.Tool("a.b", "does a b", nil, func(ctx context.Context, body []byte) ([]byte, error) { return nil, nil })
	p.ToolReadOnly("a.c", "reads", json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`),
		func(ctx context.Context, body []byte) ([]byte, error) { return nil, nil })
	if p.HandlerCount() != 3 || p.ToolCount() != 2 {
		t.Fatalf("handlers=%d tools=%d, want 3 and 2", p.HandlerCount(), p.ToolCount())
	}
	specs := p.toolsSnapshot()
	if string(specs[0].InputSchema) != `{"type":"object"}` || specs[0].ReadOnly {
		t.Errorf("nil schema / readOnly wrong: %+v", specs[0])
	}
	if !specs[1].ReadOnly {
		t.Errorf("ToolReadOnly spec not read-only: %+v", specs[1])
	}
}

func TestHandlerConn_RegisterPayloadCarriesTools(t *testing.T) {
	p := &Plugin{}
	p.Tool("a.b", "does a b", nil, func(ctx context.Context, body []byte) ([]byte, error) { return nil, nil })
	h := &HandlerConn{}
	h.SetTools(p.toolsSnapshot())
	var got struct {
		Handlers []string               `json:"handlers"`
		Tools    []pluginproto.ToolSpec `json:"tools"`
	}
	if err := json.Unmarshal(h.registerPayload([]string{"a.b"}), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Tools) != 1 || got.Tools[0].Name != "a.b" || got.Tools[0].Description != "does a b" ||
		string(got.Tools[0].InputSchema) != `{"type":"object"}` {
		t.Errorf("tools = %+v", got.Tools)
	}
	plain := &HandlerConn{}
	if strings.Contains(string(plain.registerPayload([]string{"x"})), `"tools"`) {
		t.Error("plain frame carries tools")
	}
}

// TestHandleRequest_CallerToken: the envelope's caller_token reaches the
// handler so AsCaller succeeds; a frame without one leaves AsCaller failing.
func TestHandleRequest_CallerToken(t *testing.T) {
	for name, tc := range map[string]struct {
		frame   string
		wantErr error
	}{
		"with token":    {`{"handler":"probe","body":{},"caller_token":"tok-u1"}`, nil},
		"without token": {`{"handler":"probe","body":{}}`, ErrNoCaller},
	} {
		t.Run(name, func(t *testing.T) {
			var gotErr error
			var gotBearer string
			c := &Client{apiKey: "plugin-key"}
			hc := &HandlerConn{}
			hc.SetHandlers(map[string]HandleFunc{
				"probe": func(ctx context.Context, body []byte) ([]byte, error) {
					var actx context.Context
					actx, gotErr = AsCaller(ctx)
					gotBearer = c.Bearer(actx)
					return []byte(`{}`), nil
				},
			})
			clientEnd, serverEnd := net.Pipe()
			defer clientEnd.Close()
			defer serverEnd.Close()
			done := make(chan struct{})
			go func() {
				defer close(done)
				hc.handleRequest(context.Background(), &wsConn{conn: serverEnd}, wsMessage{Type: "rpc.request", ID: "rpc-1", Payload: json.RawMessage(tc.frame)})
			}()
			_ = clientEnd.SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, _, _, err := readFrame(bufio.NewReader(clientEnd)); err != nil {
				t.Fatalf("read response frame: %v", err)
			}
			<-done
			if !errors.Is(gotErr, tc.wantErr) {
				t.Errorf("AsCaller err = %v, want %v", gotErr, tc.wantErr)
			}
			if tc.wantErr == nil && gotBearer != "tok-u1" {
				t.Errorf("Bearer = %q, want the caller token", gotBearer)
			}
			if tc.wantErr != nil && gotBearer != "plugin-key" {
				t.Errorf("Bearer = %q, want the plugin key", gotBearer)
			}
		})
	}
}
