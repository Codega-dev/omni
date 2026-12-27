package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"example.com/omni/internal/pluginproto"
	"example.com/omni/plugin"
)

// prompt bounds a refusal: far under DispatchTimeout, which is how long a
// lost call used to take, and enough for a loaded machine.
const prompt = 10 * time.Second

// answer is one HTTP reply of the plugin proxy.
type answer struct {
	status int
	body   string
	took   time.Duration
}

func (a answer) String() string {
	return fmt.Sprintf("HTTP %d after %v: %.200s", a.status, a.took, a.body)
}

// post calls handler through the proxy at base.
func post(t *testing.T, base, handler, body string) answer {
	t.Helper()
	start := time.Now()
	resp, err := http.Post(base+"/plugin/"+handler, "application/json", strings.NewReader(body))
	if err != nil {
		t.Errorf("%s: %v", handler, err)
		return answer{}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, string(b), time.Since(start)}
}

// proxyFor mounts handler and the plugin proxy over its router on one server.
func proxyFor(t *testing.T, handler *WebSocketHandler) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/subscriptions", handler)
	mux.Handle("/plugin/", NewPluginHTTPHandler(handler.Router))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// jsonString is a JSON string value that is n bytes long, quotes included.
func jsonString(n int) string { return `"` + strings.Repeat("a", n-2) + `"` }

// errorCode is the code of a refused call's JSON body.
func errorCode(a answer) string {
	var e struct{ Code, Message string }
	_ = json.Unmarshal([]byte(a.body), &e)
	if e.Message == "" {
		return ""
	}
	return e.Code
}

// TestPluginMessageSize_OtherCallsUnharmed runs the SDK against the server and
// proves a message too large for the plugin connection, in either direction,
// is refused at once with a clear error while another call on the same
// connection is in flight, and that call and later ones are answered.
func TestPluginMessageSize_OtherCallsUnharmed(t *testing.T) {
	handler, reg, _ := newRegistryTestServer(t)
	base := proxyFor(t, handler)

	p, err := plugin.New(plugin.Credentials{Endpoint: base + "/query", APIKey: "plugin:live-id"})
	if err != nil {
		t.Fatal(err)
	}
	p.Name = "live-plug"
	slowStarted, release := make(chan struct{}, 1), make(chan struct{})
	p.Handle("live.slow", func(context.Context, []byte) ([]byte, error) {
		slowStarted <- struct{}{}
		<-release
		return []byte(`"slow done"`), nil
	})
	p.Handle("live.len", func(_ context.Context, body []byte) ([]byte, error) {
		return json.Marshal(len(body))
	})
	p.Handle("live.make", func(_ context.Context, body []byte) ([]byte, error) {
		var n int
		err := json.Unmarshal(body, &n)
		return []byte(jsonString(n)), err
	})
	p.Handle("live.fail", func(context.Context, []byte) ([]byte, error) {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "%s", jsonString(pluginproto.MaxReplyBytes))
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = p.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-reg.registered:
	case <-time.After(prompt):
		t.Fatal("the plugin never registered")
	}

	// The envelope around a body is a few hundred bytes.
	const room = 4096
	for _, tc := range []struct {
		name, handler, body string
		status              int
		code                string
	}{
		{"request under the limit", "live.len", jsonString(pluginproto.MaxRequestBytes - room), 200, ""},
		{"request over the limit", "live.len", jsonString(pluginproto.MaxRequestBytes), 413, pluginproto.CodeRequestTooLarge},
		{"request over the limit once encoded", "live.len", `"` + strings.Repeat("<", pluginproto.MaxRequestBytes/4) + `"`, 413, pluginproto.CodeRequestTooLarge},
		{"answer under the limit", "live.make", fmt.Sprint(pluginproto.MaxReplyBytes - room), 200, ""},
		{"answer over the limit", "live.make", fmt.Sprint(pluginproto.MaxReplyBytes), 502, pluginproto.CodeReplyTooLarge},
		{"error over the limit", "live.fail", "{}", 502, pluginproto.CodeReplyTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slow := make(chan answer, 1)
			go func() { slow <- post(t, base, "live.slow", "{}") }()
			<-slowStarted

			got := post(t, base, tc.handler, tc.body)
			// Only a refusal is quick: a full-size answer takes seconds
			// under the race detector.
			if got.status != tc.status || errorCode(got) != tc.code || (tc.code != "" && got.took > prompt) {
				t.Errorf("got %v\nwant HTTP %d %s", got, tc.status, tc.code)
			}
			if next := post(t, base, "live.len", "{}"); next.status != 200 {
				t.Errorf("the next call: %v", next)
			}
			release <- struct{}{}
			if s := <-slow; s.status != 200 || s.body != `"slow done"` {
				t.Errorf("the call in flight: %v", s)
			}
		})
	}
	if n := len(reg.disconnected); n != 0 {
		t.Errorf("the plugin's connection dropped %d times", n)
	}
}

// rawPlugin registers handlers over a plain socket and returns it with the
// proxy's base URL: a plugin whose SDK checks no size before it sends.
func rawPlugin(t *testing.T, handlers ...string) (*websocket.Conn, *recordingRegistry, string) {
	t.Helper()
	handler, reg, dial := newRegistryTestServer(t)
	conn := dial(pluginInit("live-id"))
	payload, _ := json.Marshal(RegisterPayload{Name: "live-plug", Handlers: handlers})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	if got := mustRead(t, conn); got.Type != FrameRegistered {
		t.Fatalf("register failed: %q", got.Type)
	}
	return conn, reg, proxyFor(t, handler)
}

// callRaw starts a call and returns its request id, once the plugin has it,
// and where its answer will arrive.
func callRaw(t *testing.T, conn *websocket.Conn, base, handler string) (id string, got <-chan answer) {
	t.Helper()
	ch := make(chan answer, 1)
	go func() { ch <- post(t, base, handler, "{}") }()
	req := mustRead(t, conn)
	if req.Type != FrameRPCRequest {
		t.Fatalf("got a %q frame, want a request", req.Type)
	}
	return req.ID, ch
}

// TestPluginMessageSize_AnswerFromOlderSDK proves an answer over the limit
// costs only its own call when the plugin's SDK sent it anyway.
func TestPluginMessageSize_AnswerFromOlderSDK(t *testing.T) {
	for _, typ := range []string{FrameRPCResponse, FrameRPCError} {
		t.Run(typ, func(t *testing.T) {
			conn, reg, base := rawPlugin(t, "live.op")
			bigID, big := callRaw(t, conn, base, "live.op")
			otherID, other := callRaw(t, conn, base, "live.op")

			mustWrite(t, conn, wsMessage{ID: bigID, Type: typ, Payload: json.RawMessage(`{"result":` + jsonString(3*pluginproto.MaxReplyBytes) + `}`)})
			if a := <-big; a.status != 502 || errorCode(a) != pluginproto.CodeReplyTooLarge || a.took > prompt {
				t.Errorf("the large answer's call: %v", a)
			}
			mustWrite(t, conn, wsMessage{ID: otherID, Type: FrameRPCResponse, Payload: json.RawMessage(`{"result":"fine"}`)})
			if a := <-other; a.status != 200 || a.body != `"fine"` {
				t.Errorf("the other call: %v", a)
			}
			if n := len(reg.disconnected); n != 0 {
				t.Error("the plugin's connection dropped")
			}
		})
	}
}

// TestPluginDisconnect_EndsWaitingCalls proves a call whose plugin goes away
// is answered at once, not when its time runs out.
func TestPluginDisconnect_EndsWaitingCalls(t *testing.T) {
	conn, _, base := rawPlugin(t, "live.op")
	_, first := callRaw(t, conn, base, "live.op")
	_, second := callRaw(t, conn, base, "live.op")
	conn.Close()
	for _, ch := range []<-chan answer{first, second} {
		if a := <-ch; a.status != 502 || errorCode(a) != pluginproto.CodeDisconnected || a.took > prompt {
			t.Errorf("a waiting call: %v", a)
		}
	}
	if a := post(t, base, "live.op", "{}"); a.status != 503 {
		t.Errorf("a call after the disconnect: %v, want 503", a)
	}
}

// TestWebSocket_OversizeStillCloses proves the limit still ends a connection
// that sends anything too large but a registered plugin's answer.
func TestWebSocket_OversizeStillCloses(t *testing.T) {
	big := json.RawMessage(jsonString(wsMaxMessageBytes + 1))
	closes := func(t *testing.T, conn *websocket.Conn, msg wsMessage) {
		t.Helper()
		_ = conn.WriteJSON(msg) // the server may close before it has read it all
		_ = conn.SetReadDeadline(time.Now().Add(prompt))
		_, _, err := conn.ReadMessage()
		if ne, ok := err.(net.Error); err == nil || (ok && ne.Timeout()) {
			t.Errorf("read = %v, want a closed connection", err)
		}
	}
	t.Run("not registered", func(t *testing.T) {
		_, _, dial := newRegistryTestServer(t)
		closes(t, dial(pluginInit("live-id")), wsMessage{ID: "rpc-1", Type: FrameRPCResponse, Payload: big})
	})
	t.Run("not an answer", func(t *testing.T) {
		conn, _, _ := rawPlugin(t, "live.op")
		closes(t, conn, wsMessage{Type: FrameHeartbeat, Payload: big})
	})
}
