package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"example.com/omni/plugin"
)

func TestOmniImagesCachesPerUser(t *testing.T) {
	var blobHits atomic.Int64
	blob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		blobHits.Add(1)
		_, _ = w.Write([]byte("png-bytes"))
	}))
	defer blob.Close()
	var gqlHits atomic.Int64
	gql := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		gqlHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"data":{"filesDownloadURL":%q}}`, blob.URL+"/f1")
	}))
	defer gql.Close()

	client, err := plugin.NewClient(plugin.Credentials{Endpoint: gql.URL, APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	imgs := newOmniImages(client)
	ctx := plugin.WithCallerToken(context.Background(), "tok")

	first, err := imgs.Fetch(ctx, "u1", "f1")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if string(first) != "png-bytes" {
		t.Errorf("first = %q", first)
	}
	if gqlHits.Load() != 1 || blobHits.Load() != 1 {
		t.Fatalf("hits gql/blob = %d/%d, want 1/1", gqlHits.Load(), blobHits.Load())
	}
	second, err := imgs.Fetch(ctx, "u1", "f1")
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if string(second) != "png-bytes" {
		t.Errorf("second = %q", second)
	}
	if gqlHits.Load() != 1 || blobHits.Load() != 1 {
		t.Errorf("after cache hits gql/blob = %d/%d, want 1/1", gqlHits.Load(), blobHits.Load())
	}
	if _, err := imgs.Fetch(ctx, "u2", "f1"); err != nil {
		t.Fatalf("other user fetch: %v", err)
	}
	if gqlHits.Load() != 2 || blobHits.Load() != 2 {
		t.Errorf("after other user hits gql/blob = %d/%d, want 2/2", gqlHits.Load(), blobHits.Load())
	}
}
