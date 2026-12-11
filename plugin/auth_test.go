package plugin

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCredentialsValidate(t *testing.T) {
	cases := []struct {
		name string
		c    Credentials
		want string // substring expected in error, "" = no error
	}{
		{"ok", Credentials{Endpoint: "http://x", APIKey: "k"}, ""},
		{"missing endpoint", Credentials{APIKey: "k"}, "Endpoint"},
		{"missing key", Credentials{Endpoint: "http://x"}, "APIKey"},
		{"both missing", Credentials{}, "Endpoint"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.c.Validate()
			if tc.want == "" {
				if err != nil {
					t.Errorf("Validate = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Validate = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

func TestBootstrapContext_RetriesTransientThenSucceeds(t *testing.T) {
	oldMin, oldMax := bootstrapInitialBackoff, bootstrapMaxBackoff
	bootstrapInitialBackoff, bootstrapMaxBackoff = time.Millisecond, 5*time.Millisecond
	defer func() { bootstrapInitialBackoff, bootstrapMaxBackoff = oldMin, oldMax }()

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n := requests.Add(1); n <= 2 {
			http.Error(w, "try again", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"api_key":"k123"}`))
	}))
	defer srv.Close()

	creds, err := BootstrapContext(context.Background(), srv.URL+"/query", "test-plugin")
	if err != nil {
		t.Fatalf("BootstrapContext: %v", err)
	}
	if creds.APIKey != "k123" {
		t.Errorf("APIKey = %q, want %q", creds.APIKey, "k123")
	}
	if got := requests.Load(); got != 3 {
		t.Errorf("requests = %d, want 3", got)
	}
}

func TestBootstrapContext_ForbiddenFailsFast(t *testing.T) {
	oldMin, oldMax := bootstrapInitialBackoff, bootstrapMaxBackoff
	bootstrapInitialBackoff, bootstrapMaxBackoff = time.Millisecond, 5*time.Millisecond
	defer func() { bootstrapInitialBackoff, bootstrapMaxBackoff = oldMin, oldMax }()

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "peer check refused this OS user", http.StatusForbidden)
	}))
	defer srv.Close()

	if _, err := BootstrapContext(context.Background(), srv.URL+"/query", "test-plugin"); err == nil {
		t.Fatal("BootstrapContext with 403 should return an error")
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("requests = %d, want exactly 1", got)
	}
}

func TestBootstrapContext_ContextCancelledDuringBackoff(t *testing.T) {
	oldMin, oldMax := bootstrapInitialBackoff, bootstrapMaxBackoff
	bootstrapInitialBackoff, bootstrapMaxBackoff = 50*time.Millisecond, 100*time.Millisecond
	defer func() { bootstrapInitialBackoff, bootstrapMaxBackoff = oldMin, oldMax }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	_, err := BootstrapContext(ctx, srv.URL+"/query", "test-plugin")
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		t.Errorf("BootstrapContext = %v, want ctx.Err()", err)
	}
}

// TestEnroll_WritesFileAndConnectReadsIt pins the remote-enrolment
// round trip: Enroll redeems the token over HTTP, persists the issued
// key, and a second Connect reads the file without another request.
func TestEnroll_WritesFileAndConnectReadsIt(t *testing.T) {
	var enrollHits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/plugin/enroll" {
			http.NotFound(w, r)
			return
		}
		enrollHits++
		var body struct {
			Name  string `json:"name"`
			Token string `json:"token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil ||
			body.Name != "remote-git" || body.Token != "tok-1" {
			t.Errorf("enroll body = %+v", body)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"api_key":    "enrolled-key-1",
			"expires_at": time.Now().Add(90 * 24 * time.Hour).UTC().Format(time.RFC3339),
		})
	}))
	defer srv.Close()

	dir := t.TempDir()
	creds, err := Enroll(context.Background(), srv.URL+"/query", "remote-git", "tok-1", dir, "")
	if err != nil {
		t.Fatalf("Enroll: %v", err)
	}
	if creds.APIKey != "enrolled-key-1" || creds.Endpoint != srv.URL+"/query" {
		t.Errorf("Enroll = %+v", creds)
	}
	if creds.Refresh != nil {
		t.Error("enrolled credentials carry a Refresh; renewal arrives on the socket")
	}
	// The file exists, is owner-only, and round-trips the key.
	fi, err := os.Stat(filepath.Join(dir, credentialsFileName))
	if err != nil {
		t.Fatalf("credentials file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("credentials file mode = %o, want 600", fi.Mode().Perm())
	}

	// A second Connect reads the file without another HTTP request —
	// the token is still configured, but the stored file wins.
	creds2, err := Connect("remote-git", ConnectConfig{Endpoint: srv.URL + "/query", StateDir: dir, EnrollToken: "tok-1"})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	if creds2.APIKey != "enrolled-key-1" {
		t.Errorf("second Connect APIKey = %q, want the stored key", creds2.APIKey)
	}
	if enrollHits != 1 {
		t.Errorf("enroll requests = %d, want exactly one — the second Connect must not dial", enrollHits)
	}
}

// TestExtraRoots_HonoursCAFile pins the appliance-CA path: a one-cert
// CA-file bundle lands in the TLS config's RootCAs and verifies
// a leaf the CA signed.
func TestExtraRoots_HonoursCAFile(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	// The bundle holds exactly one certificate.
	if n := strings.Count(string(caPEM), "BEGIN CERTIFICATE"); n != 1 {
		t.Fatalf("bundle holds %d certs, want one", n)
	}
	caPath := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caPath, caPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	pool, err := extraRoots(caPath)
	if err != nil {
		t.Fatalf("extraRoots: %v", err)
	}
	if pool == nil {
		t.Fatal("extraRoots = nil, want the system pool plus the bundle")
	}
	// The pool trusts the bundle: a leaf the CA signed verifies.
	leafPriv, _ := rsa.GenerateKey(rand.Reader, 2048)
	leafDER, err := x509.CreateCertificate(rand.Reader,
		&x509.Certificate{
			SerialNumber: big.NewInt(2),
			Subject:      pkix.Name{CommonName: "leaf"},
			NotBefore:    now.Add(-time.Hour),
			NotAfter:     now.Add(time.Hour),
			DNSNames:     []string{"appliance.test"},
		},
		caTmpl, &leafPriv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(leafDER)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: "appliance.test"}); err != nil {
		t.Errorf("leaf does not verify against the bundle pool: %v", err)
	}

	// NewClient carries the pool on its TLS config.
	c, err := NewClient(Credentials{Endpoint: "https://appliance.test/query", APIKey: "k", CAFile: caPath})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	tr, ok := c.http.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil || tr.TLSClientConfig.RootCAs == nil {
		t.Errorf("client transport carries no RootCAs: %#v", c.http.Transport)
	}
}
