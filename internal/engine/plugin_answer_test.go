package engine

import (
	"encoding/json"
	"fmt"
	"runtime"
	"testing"

	"github.com/gorilla/websocket"

	"example.com/omni/internal/pluginproto"
)

// registerRaw registers name with one handler over conn and returns the
// session's plugin id.
func registerRaw(t *testing.T, conn *websocket.Conn, name, handler string) string {
	t.Helper()
	payload, _ := json.Marshal(RegisterPayload{Name: name, Handlers: []string{handler}})
	mustWrite(t, conn, wsMessage{Type: FrameRegisterHandlers, Payload: payload})
	got := mustRead(t, conn)
	var ack RegisteredPayload
	if err := json.Unmarshal(got.Payload, &ack); err != nil || got.Type != FrameRegistered || !ack.Attached {
		t.Fatalf("register %s: %q (%s)", name, got.Type, got.Payload)
	}
	return ack.PluginID
}

// TestPluginAnswer_OnlyFromTheConnectionAsked proves a call takes its answer
// only from the connection it went to: an answer that names the call but
// arrives on another socket is dropped, and the call goes on waiting for the
// real one.
func TestPluginAnswer_OnlyFromTheConnectionAsked(t *testing.T) {
	big := json.RawMessage(`{"result":` + jsonString(pluginproto.MaxReplyBytes) + `}`)
	for _, from := range []struct {
		name     string
		init     json.RawMessage
		register string // plugin name, or "" to stay unregistered
	}{
		{"an anonymous socket", nil, ""},
		{"a plugin credential that registered nothing", pluginInit("other-id"), ""},
		{"another plugin", pluginInit("other-id"), "other-plug"},
		{"another connection of the same plugin", pluginInit("live-id"), "live-plug-two"},
	} {
		for _, frame := range []struct {
			name string
			msg  wsMessage
		}{
			{"answer", wsMessage{Type: FrameRPCResponse, Payload: json.RawMessage(`{"result":"not mine"}`)}},
			{"error", wsMessage{Type: FrameRPCError, Payload: json.RawMessage(`{"code":"NOT_ALLOWED","message":"not mine"}`)}},
			{"oversized answer", wsMessage{Type: FrameRPCResponse, Payload: big}},
		} {
			if frame.name == "oversized answer" && from.register == "" {
				continue // closes the socket: TestWebSocket_OversizeStillCloses
			}
			t.Run(from.name+", "+frame.name, func(t *testing.T) {
				handler, _, dial := newRegistryTestServer(t)
				base := proxyFor(t, handler)
				asked := dial(pluginInit("live-id"))
				registerRaw(t, asked, "live-plug", "live.op")
				other := dial(from.init)
				if from.register != "" {
					registerRaw(t, other, from.register, "other.op")
				}

				id, got := callRaw(t, asked, base, "live.op")
				frame.msg.ID = id
				mustWrite(t, other, frame.msg)
				wsFence(t, other) // the server has dealt with the frame
				mustWrite(t, asked, wsMessage{ID: id, Type: FrameRPCResponse, Payload: json.RawMessage(`{"result":"mine"}`)})
				if a := <-got; a.status != 200 || a.body != `"mine"` {
					t.Errorf("the call: %v", a)
				}
			})
		}
	}
}

// TestPluginID_NeverReused proves a closed session's plugin id never names a
// later one: the registry and the operator actions (rotate, reattach, kill)
// hold ids as plain strings.
func TestPluginID_NeverReused(t *testing.T) {
	_, reg, dial := newRegistryTestServer(t)
	seen := map[string]int{}
	for i := range 60 {
		conn := dial(pluginInit("live-id"))
		id := registerRaw(t, conn, fmt.Sprintf("plug-%d", i), "live.op")
		if first, ok := seen[id]; ok {
			t.Fatalf("sessions %d and %d share the id %s", first, i, id)
		}
		seen[id] = i
		<-reg.registered
		conn.Close()
		<-reg.disconnected
		runtime.GC()
	}
}
