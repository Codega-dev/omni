package plugin

// Regression tests for the SDK TLS rule: an endpoint on another machine
// must use https (wss for a WebSocket URL) — a key is never sent to
// another machine without TLS. Loopback endpoints are unaffected.

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tlsRuleTestCAPath mints a fresh self-signed CA and writes its PEM
// bundle to a temp file, returning the path — for tests that need a
// --ca-file value the SDK actually loads.
func tlsRuleTestCAPath(t *testing.T) string {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "tls-rule-test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	return caPath
}

// tlsRuleEnrollHandler answers /plugin/enroll with a fixed key so the
// TLS-rule tests can enrol against plain and TLS httptest servers.
func tlsRuleEnrollHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/plugin/enroll" {
		http.NotFound(w, r)
		return
	}
	var body struct {
		Name  string `json:"name"`
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
		body.Name == "" || body.Token == "" {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"api_key": "tls-rule-key"})
}

func TestRequireRemoteTLS_RefusesClearTextToAnotherMachine(t *testing.T) {
	for _, endpoint := range []string{
		"http://server.example/query",
		"http://server.example:8080/query",
		"http://192.168.1.10/query",
		"http://10.0.0.5:8080/query",
		"http://[2001:db8::1]/query",
		"ws://server.example/subscriptions",
	} {
		if err := requireRemoteTLS(endpoint); err == nil {
			t.Errorf("requireRemoteTLS(%q) = nil, want refusal", endpoint)
		} else if !strings.Contains(err.Error(), endpoint) {
			t.Errorf("requireRemoteTLS(%q) = %v, want the endpoint named", endpoint, err)
		} else if !strings.Contains(err.Error(), "TLS") {
			t.Errorf("requireRemoteTLS(%q) = %v, want the TLS reason named", endpoint, err)
		}
	}
}

func TestRequireRemoteTLS_AcceptsLoopbackAndTLS(t *testing.T) {
	for _, endpoint := range []string{
		"http://localhost/query",
		"http://localhost:8080/query",
		"http://127.0.0.1/query",
		"http://127.0.0.1:8080/query",
		"http://[::1]/query",
		"http://[::1]:8080/query",
		"ws://127.0.0.1/subscriptions",
		"https://server.example/query",
		"https://192.168.1.10/query",
		"wss://server.example/subscriptions",
	} {
		if err := requireRemoteTLS(endpoint); err != nil {
			t.Errorf("requireRemoteTLS(%q) = %v, want nil", endpoint, err)
		}
	}
}

// tlsRuleLoopbackURLs returns reachable loopback variants of an httptest
// server URL: the server's own 127.0.0.1 URL, the same through the
// localhost name, and one on [::1] when the sandbox has IPv6.
func tlsRuleLoopbackURLs(t *testing.T, srv *httptest.Server) []string {
	t.Helper()
	urls := []string{
		srv.URL + "/query",
		strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/query",
	}
	l, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Logf("no IPv6 loopback, skipping [::1] case: %v", err)
		return urls
	}
	v6 := httptest.NewUnstartedServer(http.HandlerFunc(tlsRuleEnrollHandler))
	v6.Listener = l
	v6.Start()
	t.Cleanup(v6.Close)
	urls = append(urls, v6.URL+"/query")
	return urls
}

func TestEnroll_RefusesClearTextToAnotherMachine(t *testing.T) {
	endpoint := "http://192.0.2.1:8080/query" // TEST-NET-1: never routable
	dir := t.TempDir()
	_, err := Enroll(context.Background(), endpoint, "remote", "tok", dir, "")
	if err == nil {
		t.Fatal("Enroll over http to another machine should fail")
	}
	if !strings.Contains(err.Error(), endpoint) {
		t.Errorf("Enroll error = %v, want the endpoint named", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, credentialsFileName)); !os.IsNotExist(statErr) {
		t.Error("a refused enrol must not persist credentials")
	}
}

func TestEnroll_AcceptsLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(tlsRuleEnrollHandler))
	defer srv.Close()
	for _, endpoint := range tlsRuleLoopbackURLs(t, srv) {
		_, err := Enroll(context.Background(), endpoint, "local", "tok", t.TempDir(), "")
		if err != nil {
			t.Errorf("Enroll(%q) = %v, want loopback to enrol", endpoint, err)
		}
	}
}

func TestConnect_RefusesClearTextToAnotherMachine(t *testing.T) {
	endpoint := "http://server.example/query"
	// Direct enrolment path: the token is configured, but the check
	// fires before any request goes out.
	if _, err := Connect("p", ConnectConfig{
		Endpoint: endpoint, EnrollToken: "tok", StateDir: t.TempDir(),
	}); err == nil {
		t.Fatal("Connect over http to another machine should fail")
	} else if !strings.Contains(err.Error(), endpoint) {
		t.Errorf("Connect error = %v, want the endpoint named", err)
	}

	// Stored-credential path: a persisted remote http endpoint is
	// refused as well.
	dir := t.TempDir()
	if err := writeCredentials(dir, Credentials{Endpoint: endpoint, APIKey: "stored"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Connect("p", ConnectConfig{Endpoint: "https://server.example/query", StateDir: dir}); err == nil {
		t.Fatal("Connect with a stored clear-text remote endpoint should fail")
	} else if !strings.Contains(err.Error(), endpoint) {
		t.Errorf("Connect error = %v, want the stored endpoint named", err)
	}
}

func TestConnect_AcceptsLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/plugin/enroll":
			tlsRuleEnrollHandler(w, r)
		case "/plugin/bootstrap":
			_ = json.NewEncoder(w).Encode(map[string]any{"api_key": "bootstrap-key"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	for _, endpoint := range tlsRuleLoopbackURLs(t, srv) {
		creds, err := Connect("p", ConnectConfig{
			Endpoint: endpoint, EnrollToken: "tok", StateDir: t.TempDir(),
		})
		if err != nil {
			t.Errorf("Connect(%q) = %v, want loopback to connect", endpoint, err)
		} else if creds.APIKey != "tls-rule-key" {
			t.Errorf("Connect(%q) APIKey = %q, want the enrolled key", endpoint, creds.APIKey)
		}
	}
}

func TestNewClient_TLSRule(t *testing.T) {
	remote := "http://server.example/query"
	if _, err := NewClient(Credentials{Endpoint: remote, APIKey: "k"}); err == nil {
		t.Fatal("NewClient over http to another machine should fail")
	} else if !strings.Contains(err.Error(), remote) {
		t.Errorf("NewClient error = %v, want the endpoint named", err)
	}
	for _, endpoint := range []string{
		"http://localhost:8080/query",
		"http://127.0.0.1:8080/query",
		"http://[::1]:8080/query",
		"https://server.example/query",
	} {
		if _, err := NewClient(Credentials{Endpoint: endpoint, APIKey: "k"}); err != nil {
			t.Errorf("NewClient(%q) = %v, want nil", endpoint, err)
		}
	}
}

func TestNew_TLSRule(t *testing.T) {
	remote := "http://server.example/query"
	if _, err := New(Credentials{Endpoint: remote, APIKey: "k"}); err == nil {
		t.Fatal("New over http to another machine should fail")
	} else if !strings.Contains(err.Error(), remote) {
		t.Errorf("New error = %v, want the endpoint named", err)
	}
	if _, err := New(Credentials{Endpoint: "http://127.0.0.1:8080/query", APIKey: "k"}); err != nil {
		t.Errorf("New(loopback) = %v, want nil", err)
	}
}

func TestSubscriptionDial_RefusesClearTextToAnotherMachine(t *testing.T) {
	endpoint := "http://server.example/query"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s := &Subscriber{endpoint: endpoint, Field: "ticketsEvents"}
	err := s.runOnce(ctx, func(context.Context, Event) error { return nil }, nil)
	if err == nil {
		t.Fatal("subscription dial over http to another machine should fail")
	}
	if !strings.Contains(err.Error(), endpoint) {
		t.Errorf("subscription dial error = %v, want the endpoint named", err)
	}

	wsURL := "ws://server.example/subscriptions"
	if _, err := dialWebSocket(ctx, wsURL, nil, ""); err == nil {
		t.Fatal("dialWebSocket over ws to another machine should fail")
	} else if !strings.Contains(err.Error(), wsURL) {
		t.Errorf("dialWebSocket error = %v, want the URL named", err)
	}
}

// TestEnroll_CAFileAppliesToEnrol pins the appliance-CA path for the one
// request that carries the enrolment token: against an httptest TLS
// server, enrolment succeeds with the server's certificate as CAFile and
// fails without it.
func TestEnroll_CAFileAppliesToEnrol(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(tlsRuleEnrollHandler))
	defer srv.Close()
	if srv.Certificate() == nil {
		t.Fatal("TLS test server has no certificate")
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}

	creds, err := Enroll(context.Background(), srv.URL+"/query", "remote", "tok", t.TempDir(), caPath)
	if err != nil {
		t.Fatalf("Enroll with CAFile = %v, want success", err)
	}
	if creds.APIKey != "tls-rule-key" {
		t.Errorf("APIKey = %q, want the enrolled key", creds.APIKey)
	}

	if _, err := Enroll(context.Background(), srv.URL+"/query", "remote", "tok", t.TempDir(), ""); err == nil {
		t.Error("Enroll without CAFile against a private-CA server should fail")
	}
}
