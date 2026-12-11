package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/omni-plugin-search/internal/embed"
)

// probeConfig points the HTTP embedder at url with no model directory, so
// buildAndProbeEmbedder takes the HTTP path without touching a database.
func probeConfig(url string) Config {
	return loadSearchConfigFrom(map[string]string{
		"EMBED_ENDPOINT": url,
		"EMBED_MODEL":    "unclemusclez/jina-embeddings-v2-base-code",
	}, "", "")
}

// TestBuildAndProbe_MisconfiguredEndpoint: against a server that answers
// /v1/embeddings with 501, startup takes the unconfigured path — the error
// wraps ErrMisconfigured and the reason (what RunUnconfigured would show)
// contains the endpoint.
func TestBuildAndProbe_MisconfiguredEndpoint(t *testing.T) {
	const llamaBody = `{"error":{"code":501,"message":"This server does not support embeddings. Start it with ` + "`--embeddings`" + `","type":"not_supported_error"}}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = w.Write([]byte(llamaBody))
	}))
	defer s.Close()

	_, _, err := buildAndProbeEmbedder(probeConfig(s.URL))
	if err == nil {
		t.Fatal("buildAndProbeEmbedder against a 501 endpoint = nil, want a configuration error")
	}
	if !errors.Is(err, embed.ErrMisconfigured) {
		t.Errorf("buildAndProbeEmbedder = %v, want an error wrapping ErrMisconfigured", err)
	}
	if !strings.Contains(err.Error(), s.URL) {
		t.Errorf("unconfigured reason %q does not contain the endpoint %q", err.Error(), s.URL)
	}
	if !strings.Contains(err.Error(), "501") {
		t.Errorf("unconfigured reason %q does not contain the 501 status", err.Error())
	}
}

// TestBuildAndProbe_UnreachableEndpoint: against a closed port, startup
// returns a non-nil operational error (the caller exits non-zero so the
// supervisor retries) and never the unconfigured path.
func TestBuildAndProbe_UnreachableEndpoint(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := s.URL
	s.Close()

	_, _, err := buildAndProbeEmbedder(probeConfig(url))
	if err == nil {
		t.Fatal("buildAndProbeEmbedder against a closed port = nil, want an operational error")
	}
	if !errors.Is(err, embed.ErrUnreachable) {
		t.Errorf("buildAndProbeEmbedder = %v, want an error wrapping ErrUnreachable", err)
	}
	if errors.Is(err, embed.ErrMisconfigured) {
		t.Errorf("buildAndProbeEmbedder = %v, want operational, not the unconfigured path", err)
	}
	if !strings.Contains(err.Error(), url) {
		t.Errorf("operational error %q does not contain the endpoint %q", err.Error(), url)
	}
}
