package plugin

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// keyedServer accepts one key at a time, as omni does, and records each
// request's token and body. status answers a request with an accepted key.
type keyedServer struct {
	mu       sync.Mutex
	accepted string
	status   int
	tokens   []string
	bodies   []string
	url      string
}

func newKeyedServer(t *testing.T, accepted string) *keyedServer {
	t.Helper()
	s := &keyedServer{accepted: accepted, status: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		s.tokens, s.bodies = append(s.tokens, token), append(s.bodies, string(body))
		if token != s.accepted {
			http.Error(w, "auth: unrecognised API key", http.StatusUnauthorized)
			return
		}
		w.WriteHeader(s.status)
		_, _ = io.WriteString(w, `{"data":{"ok":true}}`)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s *keyedServer) saw() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.tokens)
}

// restartedClient holds the key "old", which s no longer knows; a refresh gives
// it minted.
func restartedClient(t *testing.T, s *keyedServer, minted string) (*Client, *atomic.Int32) {
	t.Helper()
	calls := &atomic.Int32{}
	c, err := NewClient(Credentials{Endpoint: s.url + "/query", APIKey: "old", Refresh: func() (string, error) {
		calls.Add(1)
		time.Sleep(30 * time.Millisecond) // long enough for others to be refused meanwhile
		return minted, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	return c, calls
}

func callPlugin(ctx context.Context, h *http.Client, url string, body io.Reader) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url+"/plugin/git.ls", body)
	if err != nil {
		return 0, "", err
	}
	res, err := h.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if req.Header.Get("Authorization") != "" {
		return 0, "", errors.New("the caller's request was changed")
	}
	return res.StatusCode, string(raw), err
}

// TestHTTPClient_SendsTheCurrentKey: a key swapped after the client was made is
// the one sent, and one swapped while a call is refused is used at once.
func TestHTTPClient_SendsTheCurrentKey(t *testing.T) {
	s := newKeyedServer(t, "rotated")
	c, err := NewClient(Credentials{Endpoint: s.url + "/query", APIKey: "old"}) // configured: never refreshes
	if err != nil {
		t.Fatal(err)
	}
	h := c.HTTPClient(5 * time.Second)
	if code, _, err := callPlugin(context.Background(), h, s.url, strings.NewReader("a")); err != nil || code != http.StatusUnauthorized {
		t.Fatalf("a configured key the server refuses: %d %v, want 401", code, err)
	}
	c.SetAPIKey("rotated")
	if code, _, err := callPlugin(context.Background(), h, s.url, strings.NewReader("b")); err != nil || code != http.StatusOK {
		t.Fatalf("after a rotation: %d %v", code, err)
	}
	if key, ok := c.renewKey(context.Background(), "old"); !ok || key != "rotated" {
		t.Errorf("a call refused under the old key gets %q %v, want the rotated one", key, ok)
	}
	if got := s.saw(); !slices.Equal(got, []string{"old", "rotated"}) {
		t.Errorf("sent %v", got)
	}
}

// TestHTTPClient_RetriesOnceAfterRestart: omni has forgotten the key; the call is
// sent again whole, with a fresh one.
func TestHTTPClient_RetriesOnceAfterRestart(t *testing.T) {
	s := newKeyedServer(t, "new")
	c, refreshed := restartedClient(t, s, "new")
	code, body, err := callPlugin(context.Background(), c.HTTPClient(5*time.Second), s.url, strings.NewReader("payload"))
	if err != nil || code != http.StatusOK || !strings.Contains(body, "ok") {
		t.Fatalf("%d %q %v", code, body, err)
	}
	if got := s.saw(); !slices.Equal(got, []string{"old", "new"}) || !slices.Equal(s.bodies, []string{"payload", "payload"}) || refreshed.Load() != 1 {
		t.Errorf("sent %v with %q after %d refreshes", got, s.bodies, refreshed.Load())
	}
}

// TestHTTPClient_ManyCallsOneRefresh: calls refused together, Execute's among
// them, all succeed on one new key.
func TestHTTPClient_ManyCallsOneRefresh(t *testing.T) {
	s := newKeyedServer(t, "new")
	c, refreshed := restartedClient(t, s, "new")
	h := c.HTTPClient(5 * time.Second)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				if _, err := c.Execute(context.Background(), "{ ok }", nil); err != nil {
					t.Errorf("Execute: %v", err)
				}
				return
			}
			if code, _, err := callPlugin(context.Background(), h, s.url, strings.NewReader("x")); err != nil || code != http.StatusOK {
				t.Errorf("call: %d %v", code, err)
			}
		}()
	}
	wg.Wait()
	if refreshed.Load() != 1 {
		t.Errorf("%d refreshes, want 1", refreshed.Load())
	}
}

// TestHTTPClient_StillRefusedAfterRefresh: one refresh, one more attempt, and the
// server's own answer.
func TestHTTPClient_StillRefusedAfterRefresh(t *testing.T) {
	s := newKeyedServer(t, "something else")
	c, refreshed := restartedClient(t, s, "new")
	h := c.HTTPClient(5 * time.Second)
	for range 2 { // the second call finds the cooldown spent
		code, body, err := callPlugin(context.Background(), h, s.url, strings.NewReader("x"))
		if err != nil || code != http.StatusUnauthorized || !strings.Contains(body, "unrecognised") {
			t.Errorf("%d %q %v, want the 401", code, body, err)
		}
	}
	if got := s.saw(); !slices.Equal(got, []string{"old", "new", "new"}) || refreshed.Load() != 1 {
		t.Errorf("sent %v after %d refreshes", got, refreshed.Load())
	}
}

// TestHTTPClient_CallersTokenIsTheirs: a refused person's token is never retried,
// refreshed or replaced by the plugin's key.
func TestHTTPClient_CallersTokenIsTheirs(t *testing.T) {
	s := newKeyedServer(t, "new")
	c, refreshed := restartedClient(t, s, "new")
	h := c.HTTPClient(5 * time.Second)

	ctx, err := AsCaller(WithCallerToken(context.Background(), "person"))
	if err != nil {
		t.Fatal(err)
	}
	if code, _, err := callPlugin(ctx, h, s.url, strings.NewReader("x")); err != nil || code != http.StatusUnauthorized {
		t.Errorf("AsCaller: %d %v", code, err)
	}
	req, _ := http.NewRequest(http.MethodPost, s.url+"/plugin/search.query", strings.NewReader("x"))
	req.Header.Set("Authorization", "Bearer by hand")
	res, err := h.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if got := s.saw(); !slices.Equal(got, []string{"person", "by hand"}) || refreshed.Load() != 0 || c.APIKey() != "old" {
		t.Errorf("sent %v, %d refreshes, key %q", got, refreshed.Load(), c.APIKey())
	}
	// Back as itself, the plugin has its own key again.
	if code, _, err := callPlugin(AsSelf(ctx), h, s.url, strings.NewReader("x")); err != nil || code != http.StatusOK {
		t.Errorf("AsSelf: %d %v", code, err)
	}
}

// TestHTTPClient_RepeatsOnlyWhatWasRefused: a body that can be read once is sent
// once, and an answer other than 401 is never asked for again.
func TestHTTPClient_RepeatsOnlyWhatWasRefused(t *testing.T) {
	s := newKeyedServer(t, "new")
	c, refreshed := restartedClient(t, s, "new")
	h := c.HTTPClient(5 * time.Second)
	if code, _, err := callPlugin(context.Background(), h, s.url, io.MultiReader(strings.NewReader("once"))); err != nil || code != http.StatusUnauthorized {
		t.Errorf("a body with no second copy: %d %v", code, err)
	}
	if refreshed.Load() != 0 || len(s.saw()) != 1 {
		t.Errorf("sent %v after %d refreshes", s.saw(), refreshed.Load())
	}
	c.SetAPIKey("new")
	for _, status := range []int{http.StatusForbidden, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		before := len(s.saw())
		s.mu.Lock()
		s.status = status
		s.mu.Unlock()
		if code, _, err := callPlugin(context.Background(), h, s.url, strings.NewReader("x")); err != nil || code != status || len(s.saw()) != before+1 {
			t.Errorf("%d: got %d %v after %d attempts", status, code, err, len(s.saw())-before)
		}
	}
}

// TestHTTPClient_KeyStaysWithOmni: no other host sees a token, whether it is
// asked directly or omni redirects there.
func TestHTTPClient_KeyStaysWithOmni(t *testing.T) {
	var seen []string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer other.Close()
	omni := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/bytes", http.StatusFound)
	}))
	defer omni.Close()
	c, err := NewClient(Credentials{Endpoint: omni.URL + "/query", APIKey: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	for _, url := range []string{other.URL, omni.URL + "/files/a"} {
		res, err := c.HTTPClient(5 * time.Second).Get(url)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}
	if !slices.Equal(seen, []string{"", ""}) {
		t.Errorf("another host was sent %q", seen)
	}
}

// beforeWrite calls do before each write.
type beforeWrite struct {
	net.Conn
	do func()
}

func (c *beforeWrite) Write(b []byte) (int, error) {
	c.do()
	return c.Conn.Write(b)
}

// TestHandlerConn_Pump_KeyRenewedByAnotherCall: a registration refused under a key
// that a call has replaced meanwhile dials again, though the cooldown is spent.
func TestHandlerConn_Pump_KeyRenewedByAnotherCall(t *testing.T) {
	clientEnd, serverEnd := net.Pipe()
	defer clientEnd.Close()
	c, err := NewClient(Credentials{Endpoint: "http://localhost", APIKey: "old", Refresh: func() (string, error) { return "new", nil }})
	if err != nil {
		t.Fatal(err)
	}
	hc := NewHandlerConn(c)
	hc.SetHandlers(map[string]HandleFunc{"x.y": func(context.Context, []byte) ([]byte, error) { return nil, nil }})
	// The server has read connection_init, under the old key, when it first
	// answers; by then an HTTP call has been refused and has got a new key.
	go serveHandlerConnError(t, &beforeWrite{Conn: serverEnd, do: sync.OnceFunc(func() { c.maybeRefresh() })},
		`[{"message":"registration requires a plugin credential in connection_init"}]`)
	if err := hc.pump(context.Background(), &wsConn{conn: clientEnd, r: bufio.NewReader(clientEnd)}); err == nil || errors.Is(err, ErrRegistrationRejected) {
		t.Errorf("pump: %v, want an error that is dialled again", err)
	}
}
