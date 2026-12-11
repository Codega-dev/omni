package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// rotatingKeyServer is a fake engine whose accepted key rotates mid-test —
// the shape of an omni restart, which forgets every bootstrap key it minted.
// Requests bearing any other key get the auth middleware's plain-text 401,
// which surfaces on the client as a decode-envelope error carrying the 401
// status.
type rotatingKeyServer struct {
	mu       sync.Mutex
	accepted string
	seen     []string
	srv      *httptest.Server
}

func newRotatingKeyServer(t *testing.T, accepted string) *rotatingKeyServer {
	t.Helper()
	s := &rotatingKeyServer{accepted: accepted}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.seen = append(s.seen, key)
		if key != s.accepted {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("auth: unrecognised API key"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data": {"ok": true}}`))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *rotatingKeyServer) rotate(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accepted = key
}

func (s *rotatingKeyServer) saw(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.seen {
		if k == key {
			return true
		}
	}
	return false
}

// TestClient_Execute_RefreshesBootstrapKeyOnRestart is the core Plan 54
// scenario: omni restarts mid-run, forgets the bootstrap key it issued, and
// the client's next HTTP call 401s. The SDK re-bootstraps once and the
// retry succeeds with the fresh key.
func TestClient_Execute_RefreshesBootstrapKeyOnRestart(t *testing.T) {
	s := newRotatingKeyServer(t, "old-key")

	var calls atomic.Int32
	c, err := NewClient(Credentials{
		Endpoint: s.srv.URL,
		APIKey:   "old-key",
		Refresh: func() (string, error) {
			calls.Add(1)
			return "new-key", nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// Sanity: the stale key works while the server still knows it.
	if _, err := c.Execute(context.Background(), "{ ok }", nil); err != nil {
		t.Fatalf("Execute before rotation: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("Refresh called %d times on a healthy server, want 0", calls.Load())
	}

	// omni restarts: every minted key is forgotten; the bootstrap
	// re-issues new-key for the same name.
	s.rotate("new-key")

	raw, err := c.Execute(context.Background(), "{ ok }", nil)
	if err != nil {
		t.Fatalf("Execute after rotation: %v", err)
	}
	if !strings.Contains(string(raw), `"ok"`) {
		t.Errorf("response data missing ok: %s", raw)
	}
	if calls.Load() != 1 {
		t.Errorf("Refresh called %d times, want 1", calls.Load())
	}
	if got := c.APIKey(); got != "new-key" {
		t.Errorf("APIKey = %q, want new-key", got)
	}
	if !s.saw("old-key") || !s.saw("new-key") {
		t.Errorf("server saw keys %v, want both the stale and the fresh key", s.seen)
	}
}

// TestClient_Execute_RefreshThrottledToOnePerCooldown pins the share of the
// burst rule that HTTP can see: a second 401 inside the 10s cooldown fails
// as before instead of re-bootstrapping again.
func TestClient_Execute_RefreshThrottledToOnePerCooldown(t *testing.T) {
	s := newRotatingKeyServer(t, "old-key")

	var calls atomic.Int32
	c, err := NewClient(Credentials{
		Endpoint: s.srv.URL,
		APIKey:   "old-key",
		Refresh: func() (string, error) {
			calls.Add(1)
			return "new-key", nil
		},
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	s.rotate("new-key")
	if _, err := c.Execute(context.Background(), "{ ok }", nil); err != nil {
		t.Fatalf("Execute after rotation: %v", err)
	}

	// The server moves on again before the cooldown expires.
	s.rotate("newer-key")
	if _, err := c.Execute(context.Background(), "{ ok }", nil); err == nil {
		t.Fatal("expected an error when the key rotates twice inside the cooldown")
	}
	if calls.Load() != 1 {
		t.Errorf("Refresh called %d times, want 1 (cooldown)", calls.Load())
	}
}

// TestClient_Execute_NoRefreshFailsAsBefore pins the configured-key half of
// the contract: without Refresh a 401 stays a loud failure.
func TestClient_Execute_NoRefreshFailsAsBefore(t *testing.T) {
	s := newRotatingKeyServer(t, "new-key") // never knows "old-key"

	c, err := NewClient(Credentials{Endpoint: s.srv.URL, APIKey: "old-key"})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := c.Execute(context.Background(), "{ ok }", nil); err == nil {
		t.Fatal("expected a 401 failure without Refresh")
	}
	if got := c.APIKey(); got != "old-key" {
		t.Errorf("APIKey = %q, want the configured key untouched", got)
	}
}

// serveHandlerConnError plays the server side of the registration dance up
// to the refusal: connection_init/ack, register_handlers, then an error
// frame carrying payload.
func serveHandlerConnError(t *testing.T, conn net.Conn, payload string) {
	t.Helper()
	defer conn.Close()
	r := bufio.NewReader(conn)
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
		_ = writeFrame(conn, opText, b, false)
	}
	if m := recv(); m.Type != "connection_init" {
		t.Errorf("server: expected connection_init, got %q", m.Type)
		return
	}
	send(wsMessage{Type: "connection_ack"})
	if m := recv(); m.Type != "register_handlers" {
		t.Errorf("server: expected register_handlers, got %q", m.Type)
		return
	}
	send(wsMessage{Type: "error", Payload: json.RawMessage(payload)})
}

// TestHandlerConn_Pump_RefreshesOnCredentialRejection: the server forgot the
// bootstrap key, so registration is refused as a credential failure. The
// pump re-bootstraps instead of terminally rejecting, and the next dial
// carries the fresh key.
func TestHandlerConn_Pump_RefreshesOnCredentialRejection(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	go serveHandlerConnError(t, serverEnd,
		`[{"message":"registration requires a plugin credential in connection_init"}]`)

	var calls atomic.Int32
	c, _ := NewClient(Credentials{
		Endpoint: "http://localhost",
		APIKey:   "old-key",
		Refresh: func() (string, error) {
			calls.Add(1)
			return "new-key", nil
		},
	})
	hc := NewHandlerConn(c)
	hc.SetHandlers(map[string]HandleFunc{
		"ping": func(ctx context.Context, body []byte) ([]byte, error) { return body, nil },
	})

	err := hc.pump(context.Background(), &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)})
	if err == nil {
		t.Fatal("expected pump to return after the rejection")
	}
	if errors.Is(err, ErrRegistrationRejected) {
		t.Fatalf("credential rejection after refresh should not be terminal: %v", err)
	}
	if calls.Load() != 1 {
		t.Errorf("Refresh called %d times, want 1", calls.Load())
	}
	if got := c.APIKey(); got != "new-key" {
		t.Errorf("APIKey = %q, want new-key", got)
	}
	if got := hc.currentKey(); got != "new-key" {
		t.Errorf("next dial would use %q, want the refreshed key", got)
	}
}

// TestHandlerConn_Pump_AdminRejectionNeverRefreshes: the administrator's
// verdict is an operator decision — re-bootstrapping could not change it.
func TestHandlerConn_Pump_AdminRejectionNeverRefreshes(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	go serveHandlerConnError(t, serverEnd,
		`[{"message":"plugin \"x\" was rejected by the administrator: untrusted source"}]`)

	var calls atomic.Int32
	c, _ := NewClient(Credentials{
		Endpoint: "http://localhost",
		APIKey:   "old-key",
		Refresh: func() (string, error) {
			calls.Add(1)
			return "new-key", nil
		},
	})
	hc := NewHandlerConn(c)

	err := hc.pump(context.Background(), &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)})
	if !errors.Is(err, ErrRegistrationRejected) {
		t.Fatalf("admin rejection should stay terminal, got: %v", err)
	}
	if calls.Load() != 0 {
		t.Errorf("Refresh called %d times on an admin rejection, want 0", calls.Load())
	}
	if got := c.APIKey(); got != "old-key" {
		t.Errorf("APIKey = %q, want the key untouched", got)
	}
}

// TestHandlerConn_Pump_NoRefreshFailsAsBefore: a configured key (no
// Refresh) keeps the old terminal behaviour on a credential failure.
func TestHandlerConn_Pump_NoRefreshFailsAsBefore(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	go serveHandlerConnError(t, serverEnd,
		`[{"message":"registration requires a plugin credential in connection_init"}]`)

	c, _ := NewClient(Credentials{Endpoint: "http://localhost", APIKey: "old-key"})
	hc := NewHandlerConn(c)

	err := hc.pump(context.Background(), &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)})
	if !errors.Is(err, ErrRegistrationRejected) {
		t.Fatalf("expected terminal ErrRegistrationRejected without Refresh, got: %v", err)
	}
}

// TestHandlerConn_Pump_NonCredentialRejectionNeverRefreshes: an ownership
// refusal is an operator problem, not a forgotten key — no refresh.
func TestHandlerConn_Pump_NonCredentialRejectionNeverRefreshes(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	go serveHandlerConnError(t, serverEnd,
		`[{"message":"handler \"embed\" is exclusively owned by another identity"}]`)

	var calls atomic.Int32
	c, _ := NewClient(Credentials{
		Endpoint: "http://localhost",
		APIKey:   "old-key",
		Refresh: func() (string, error) {
			calls.Add(1)
			return "new-key", nil
		},
	})
	hc := NewHandlerConn(c)

	err := hc.pump(context.Background(), &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)})
	if !errors.Is(err, ErrRegistrationRejected) {
		t.Fatalf("ownership refusal should stay terminal, got: %v", err)
	}
	if calls.Load() != 0 {
		t.Errorf("Refresh called %d times on an ownership refusal, want 0", calls.Load())
	}
}

// serveSubscriptionError plays the server side of a subscription up to the
// refusal: connection_init/ack, subscribe, then an error frame.
func serveSubscriptionError(t *testing.T, conn net.Conn, payload string) {
	t.Helper()
	defer conn.Close()
	r := bufio.NewReader(conn)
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
		_ = writeFrame(conn, opText, b, false)
	}
	if m := recv(); m.Type != "connection_init" {
		t.Errorf("server: expected connection_init, got %q", m.Type)
		return
	}
	send(wsMessage{Type: "connection_ack"})
	if m := recv(); m.Type != "subscribe" {
		t.Errorf("server: expected subscribe, got %q", m.Type)
		return
	}
	send(wsMessage{ID: subscriptionID, Type: "error", Payload: json.RawMessage(payload)})
}

// TestSubscriber_Pump_RefreshesOnNotAuthorized: a subscription refused as
// "not authorized" right after reconnect means the server forgot the
// bootstrap key. The pump refreshes once so the Run loop's reconnect dials
// with the fresh key.
func TestSubscriber_Pump_RefreshesOnNotAuthorized(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	go serveSubscriptionError(t, serverEnd,
		`[{"message":"not authorized to subscribe Tickets"}]`)

	var calls atomic.Int32
	c, _ := NewClient(Credentials{
		Endpoint: "http://localhost",
		APIKey:   "old-key",
		Refresh: func() (string, error) {
			calls.Add(1)
			return "new-key", nil
		},
	})
	s := NewSubscriber(c)
	s.Field = "ticketsEvents"
	noop := func(context.Context, Event) error { return nil }

	err := s.pump(context.Background(), &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)}, noop, nil)
	if err == nil {
		t.Fatal("expected pump to return after the refusal")
	}
	var se *SubscriptionError
	if !errors.As(err, &se) {
		t.Fatalf("err is %T, want *SubscriptionError", err)
	}
	if calls.Load() != 1 {
		t.Errorf("Refresh called %d times, want 1", calls.Load())
	}
	if got := c.APIKey(); got != "new-key" {
		t.Errorf("APIKey = %q, want new-key", got)
	}
}

// TestSubscriber_Pump_NoRefreshFailsAsBefore: without Refresh the refusal
// just ends the attempt with the key untouched.
func TestSubscriber_Pump_NoRefreshFailsAsBefore(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	go serveSubscriptionError(t, serverEnd,
		`[{"message":"not authorized to subscribe Tickets"}]`)

	c, _ := NewClient(Credentials{Endpoint: "http://localhost", APIKey: "old-key"})
	s := NewSubscriber(c)
	s.Field = "ticketsEvents"
	noop := func(context.Context, Event) error { return nil }

	if err := s.pump(context.Background(), &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)}, noop, nil); err == nil {
		t.Fatal("expected pump to return after the refusal")
	}
	if got := c.APIKey(); got != "old-key" {
		t.Errorf("APIKey = %q, want the configured key untouched", got)
	}
}

// TestClient_MaybeRefresh_CoalescesBurst: twenty connections dropping
// together cause one bootstrap call, not twenty — the cooldown stamp is
// taken before the Refresh call, so concurrent failures serialise on the
// mutex and only the first reaches the network.
func TestClient_MaybeRefresh_CoalescesBurst(t *testing.T) {
	var calls atomic.Int32
	c, _ := NewClient(Credentials{
		Endpoint: "http://localhost",
		APIKey:   "old-key",
		Refresh: func() (string, error) {
			calls.Add(1)
			time.Sleep(50 * time.Millisecond) // widen the race window
			return "new-key", nil
		},
	})

	const burst = 20
	var wg sync.WaitGroup
	for i := 0; i < burst; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.maybeRefresh()
		}()
	}
	wg.Wait()

	if calls.Load() != 1 {
		t.Errorf("Refresh called %d times for a burst of %d, want 1", calls.Load(), burst)
	}
	if got := c.APIKey(); got != "new-key" {
		t.Errorf("APIKey = %q, want new-key", got)
	}
}

// TestShouldRefreshAfterRejection pins the shared gate: credential-looking
// failures refresh, the administrator's verdict and operator problems do
// not.
func TestShouldRefreshAfterRejection(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{`[{"message":"registration requires a plugin credential in connection_init"}]`, true},
		{"auth: unrecognised API key", true},
		{"auth: unrecognized API key", true},
		{`[{"message":"not authorized to subscribe Tickets"}]`, true},
		{"registration requires an authenticated identity", true},
		{`plugin "x" was rejected by the administrator: untrusted source`, false},
		// The administrator's verdict wins even when the message also
		// names a credential.
		{`rejected by the administrator: missing credential for plugin "x"`, false},
		{`handler "embed" is exclusively owned by another identity`, false},
		{"", false},
	}
	for _, tc := range cases {
		if got := shouldRefreshAfterRejection(tc.msg); got != tc.want {
			t.Errorf("shouldRefreshAfterRejection(%q) = %v, want %v", tc.msg, got, tc.want)
		}
	}
}
