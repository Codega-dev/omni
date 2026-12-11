package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// testChatConfig builds the serverConfig the bridge helpers read: the
// harness URL (MCI_CHAT_URL ini key) plus a timeout. The bearer
// (MCI_CHAT_TOKEN) is a secret: each test passes it to the handler.
func testChatConfig(url string, timeoutSecs int) serverConfig {
	if timeoutSecs <= 0 {
		timeoutSecs = 600
	}
	return serverConfig{MCIChatURL: url, MCIChatTimeoutSecs: timeoutSecs}
}

// TestChatUpstream_FromServerConfig: the bridge reads the URL and timeout
// from serverConfig (ini + defaults) — never from the environment.
func TestChatUpstream_FromServerConfig(t *testing.T) {
	cfg := serverConfigFrom(map[string]string{
		"MCI_CHAT_URL":          "http://harness.test/v1/chat/completions",
		"MCI_CHAT_TIMEOUT_SECS": "45",
	})
	if got := chatUpstreamURL(cfg); got != "http://harness.test/v1/chat/completions" {
		t.Errorf("url = %q", got)
	}
	if got := chatUpstreamTimeout(cfg); got != 45*time.Second {
		t.Errorf("timeout = %v, want 45s", got)
	}
	def := serverConfigFrom(map[string]string{})
	if got := chatUpstreamURL(def); got != "http://127.0.0.1:11500/v1/chat/completions" {
		t.Errorf("default url = %q", got)
	}
	if got := chatUpstreamTimeout(def); got != 10*time.Minute {
		t.Errorf("default timeout = %v, want 10m", got)
	}
}

// The bridge relays the body verbatim and forwards the harness bearer — the
// client must never see mci's address or token.
func TestChatBridgeHandler_ProxiesBodyAndToken(t *testing.T) {
	var gotBody, gotAuth, gotCT string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody, gotAuth, gotCT = string(b), r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"object":"chat.completion","choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer up.Close()

	cfg := testChatConfig(up.URL+"/v1/chat/completions", 600)
	t.Setenv("MCI_CHAT_TOKEN", "env-token") // ignored: the token is a handler argument

	body := `{"model":"m","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function"}]}`
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	w := httptest.NewRecorder()
	chatBridgeHandler(cfg, "harness-secret").ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if gotBody != body {
		t.Errorf("upstream got %q, want verbatim %q", gotBody, body)
	}
	if gotAuth != "Bearer harness-secret" {
		t.Errorf("upstream auth = %q, want harness bearer", gotAuth)
	}
	if gotCT != "application/json" {
		t.Errorf("upstream content-type = %q", gotCT)
	}
	if !strings.Contains(w.Body.String(), `"content":"hi"`) {
		t.Errorf("reply not relayed: %s", w.Body.String())
	}
}

// Unknown fields (tools from a harness-capable client) must pass through,
// not 400: the bridge is dumber than both ends by design.
func TestChatBridgeHandler_NoTokenMeansNoGate(t *testing.T) {
	var gotAuth string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Write([]byte(`{}`))
	}))
	defer up.Close()

	cfg := testChatConfig(up.URL+"/v1/chat/completions", 600)
	t.Setenv("MCI_CHAT_TOKEN", "env-token") // a token only in the environment is ignored

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"x"}]}`))
	chatBridgeHandler(cfg, "").ServeHTTP(httptest.NewRecorder(), r)
	if gotAuth != "" {
		t.Errorf("upstream auth = %q, want none when the secrets file has no MCI_CHAT_TOKEN", gotAuth)
	}
}

func TestChatBridgeHandler_MethodAndBody(t *testing.T) {
	cfg := testChatConfig("http://127.0.0.1:1/v1/chat/completions", 600)
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		r := httptest.NewRequest(method, "/v1/chat/completions", nil)
		w := httptest.NewRecorder()
		chatBridgeHandler(cfg, "").ServeHTTP(w, r)
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s: status = %d, want 405", method, w.Code)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("   "))
	w := httptest.NewRecorder()
	chatBridgeHandler(cfg, "").ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Errorf("empty body: status = %d, want 400", w.Code)
	}
}

// Upstream errors keep status and body: a 503+Retry-After from mci's
// interactive lane must reach the client intact, not flattened to 502.
func TestChatBridgeHandler_UpstreamErrorPassthrough(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"error":{"message":"busy"}}`))
	}))
	defer up.Close()

	cfg := testChatConfig(up.URL+"/v1/chat/completions", 600)

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"x"}]}`))
	w := httptest.NewRecorder()
	chatBridgeHandler(cfg, "").ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 passthrough", w.Code)
	}
	if w.Header().Get("Retry-After") != "5" {
		t.Errorf("Retry-After = %q, want passthrough", w.Header().Get("Retry-After"))
	}
	if !strings.Contains(w.Body.String(), "busy") {
		t.Errorf("upstream body lost: %s", w.Body.String())
	}
}

// A harness that refuses the dial is a bridge-shaped 504. The target is a
// loopback listener opened and closed at once: some hosts silently drop
// low ports instead of refusing them. The configured timeout is far above
// the return bound, so a dial that hangs fails here.
func TestChatBridgeHandler_UnreachableHarness(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := testChatConfig("http://"+addr+"/v1/chat/completions", 30)

	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"x"}]}`))
	w := httptest.NewRecorder()
	start := time.Now()
	chatBridgeHandler(cfg, "").ServeHTTP(w, r)
	if took := time.Since(start); took >= 5*time.Second {
		t.Errorf("handler took %v, want under 5s for a refused dial", took)
	}
	if w.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504 for unreachable harness", w.Code)
	}
	if !strings.Contains(w.Body.String(), "omni_chat_bridge") {
		t.Errorf("error type not bridge-shaped: %s", w.Body.String())
	}
}

// A harness that accepts the request but never answers is cut off by the
// request's deadline with a bridge-shaped 504.
func TestChatBridgeHandler_HarnessDeadline(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	// Release before Close: Server.Close waits for running handlers.
	t.Cleanup(func() {
		close(release)
		up.Close()
	})
	cfg := testChatConfig(up.URL+"/v1/chat/completions", 30)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"x"}]}`)).WithContext(ctx)
	w := httptest.NewRecorder()
	start := time.Now()
	chatBridgeHandler(cfg, "").ServeHTTP(w, r)
	if took := time.Since(start); took >= 5*time.Second {
		t.Errorf("handler took %v, want under 5s with a 50ms deadline", took)
	}
	if w.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want 504 for a harness that never answers", w.Code)
	}
	if !strings.Contains(w.Body.String(), "omni_chat_bridge") {
		t.Errorf("error type not bridge-shaped: %s", w.Body.String())
	}
}

func TestChatModelsHandler_ProxiesUpstream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("upstream path = %s, want /v1/models", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer up.Close()

	cfg := testChatConfig(up.URL+"/v1/chat/completions", 600)

	r := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	w := httptest.NewRecorder()
	chatModelsHandler(cfg, "").ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"object":"list"`) {
		t.Errorf("models body not relayed: %s", w.Body.String())
	}
}
