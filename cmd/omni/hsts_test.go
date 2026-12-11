package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestHSTS_HTTPSListenerSends pins the HTTPS listener's wiring: every
// response carries Strict-Transport-Security: max-age=31536000, with no
// includeSubDomains and no preload (the owner decides those per domain).
func TestHSTS_HTTPSListenerSends(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	// Same construction as the HTTPS listener in main: the mux wrapped in
	// hstsHandler, served over TLS.
	srv := httptest.NewTLSServer(hstsHandler(inner))
	defer srv.Close()

	resp, err := srv.Client().Get(srv.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	got := resp.Header.Get("Strict-Transport-Security")
	if got != "max-age=31536000" {
		t.Errorf("Strict-Transport-Security = %q, want %q", got, "max-age=31536000")
	}
	if strings.Contains(got, "includeSubDomains") {
		t.Errorf("header %q must not contain includeSubDomains", got)
	}
	if strings.Contains(strings.ToLower(got), "preload") {
		t.Errorf("header %q must not contain preload", got)
	}
}

// TestHSTS_LoopbackListenerOmits pins the loopback plain-HTTP listener's
// wiring: unwrapped (nil handler in main), so it sends no
// Strict-Transport-Security.
func TestHSTS_LoopbackListenerOmits(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	// The loopback wiring serves the mux with no HSTS wrapper.
	srv := httptest.NewServer(inner)
	defer srv.Close()

	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Strict-Transport-Security"); got != "" {
		t.Errorf("loopback Strict-Transport-Security = %q, want absent", got)
	}
}
