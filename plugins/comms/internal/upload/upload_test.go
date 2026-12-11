package upload

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeGraphQL struct {
	replies map[string]string
	puts    int
}

func (f *fakeGraphQL) Do(ctx context.Context, query string, vars map[string]any, out any) error {
	for sub, raw := range f.replies {
		if strings.Contains(query, sub) {
			return json.Unmarshal([]byte(raw), out)
		}
	}
	return fmt.Errorf("unexpected query: %.60s", query)
}

func TestUploadDedupsByName(t *testing.T) {
	g := &fakeGraphQL{replies: map[string]string{
		"files(filter": `{"files":[{"id":"f-known"}]}`,
	}}
	c := Client{GraphQL: g}
	id, err := c.Upload(context.Background(), "att-abc-x.png", "image/png", []byte("x"))
	if err != nil || id != "f-known" {
		t.Fatalf("id=%q err=%v, want the existing row", id, err)
	}
}

func TestUploadFullFlow(t *testing.T) {
	var putBody []byte
	var putCT string
	put := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		putBody, _ = io.ReadAll(r.Body)
		putCT = r.Header.Get("Content-Type")
		w.WriteHeader(http.StatusOK)
	}))
	defer put.Close()
	c := Client{GraphQL: &flowGraphQL{putURL: put.URL}, HTTP: put.Client()}
	id, err := c.Upload(context.Background(), "att-abc-y.pdf", "application/pdf", []byte("bytes"))
	if err != nil || id != "f-new" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	if string(putBody) != "bytes" || putCT != "application/pdf" {
		t.Fatalf("put body=%q ct=%q", putBody, putCT)
	}
}

// flowGraphQL replays the request→confirm envelope pair around the test
// PUT server.
type flowGraphQL struct {
	putURL string
}

func (f *flowGraphQL) Do(ctx context.Context, query string, vars map[string]any, out any) error {
	switch {
	case strings.Contains(query, "files(filter"):
		return json.Unmarshal([]byte(`{"files":[]}`), out)
	case strings.Contains(query, "requestUploadFiles"):
		raw, _ := json.Marshal(map[string]any{"requestUploadFiles": map[string]any{
			"id": "u-1", "presignedURL": f.putURL, "method": "PUT", "headers": []any{},
		}})
		return json.Unmarshal(raw, out)
	case strings.Contains(query, "confirmUploadFiles"):
		return json.Unmarshal([]byte(`{"confirmUploadFiles":{"id":"f-new"}}`), out)
	default:
		return fmt.Errorf("unexpected query: %.60s", query)
	}
}
