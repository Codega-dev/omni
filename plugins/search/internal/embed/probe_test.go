package embed

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// embeddingsBody renders one OpenAI-compatible /v1/embeddings response with
// the given widths, one vector per width.
func embeddingsBody(widths ...int) []byte {
	type datum struct {
		Embedding []float32 `json:"embedding"`
		Index     int       `json:"index"`
	}
	data := make([]datum, len(widths))
	for i, w := range widths {
		v := make([]float32, w)
		for j := range v {
			v[j] = 0.01
		}
		data[i] = datum{Embedding: v, Index: i}
	}
	b, _ := json.Marshal(map[string]any{"data": data})
	return b
}

func TestProbe(t *testing.T) {
	llamaBody := `{"error":{"code":501,"message":"This server does not support embeddings. Start it with ` + "`--embeddings`" + `","type":"not_supported_error"}}`

	closedURL := func() string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		url := s.URL
		s.Close()
		return url
	}()

	cases := []struct {
		name    string
		handler http.HandlerFunc
		url     string // when set, handler is ignored
		wantErr error  // nil, ErrMisconfigured, or ErrUnreachable
		// wantContains lists substrings the probe error must carry.
		wantContains []string
	}{
		{
			name: "ok 768",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(embeddingsBody(Dims))
			},
		},
		{
			name: "llama 501",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotImplemented)
				_, _ = w.Write([]byte(llamaBody))
			},
			wantErr:      ErrMisconfigured,
			wantContains: []string{"501", "--embeddings"},
		},
		{
			name: "wrong width",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(embeddingsBody(384))
			},
			wantErr:      ErrMisconfigured,
			wantContains: []string{"384", fmt.Sprint(Dims)},
		},
		{
			name:         "closed port",
			url:          closedURL,
			wantErr:      ErrUnreachable,
			wantContains: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url := tc.url
			if url == "" {
				s := httptest.NewServer(tc.handler)
				defer s.Close()
				url = s.URL
			}
			e := NewHTTPEmbedder(url, "unclemusclez/jina-embeddings-v2-base-code")
			if got := e.Endpoint(); got != url {
				t.Errorf("Endpoint() = %q, want %q", got, url)
			}
			err := Probe(e)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("Probe = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Probe = %v, want error wrapping %v", err, tc.wantErr)
			}
			for _, sub := range tc.wantContains {
				if !strings.Contains(err.Error(), sub) {
					t.Errorf("Probe error %q does not contain %q", err.Error(), sub)
				}
			}
		})
	}
}

func TestProbeFakePasses(t *testing.T) {
	if err := Probe(FakeEmbedder{}); err != nil {
		t.Fatalf("Probe(FakeEmbedder) = %v, want nil", err)
	}
}
