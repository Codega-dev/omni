// Package embed converts text chunks into dense vector embeddings. The
// Embedder interface decouples the rest of the plugin from the specific model
// and runtime used. HTTPEmbedder calls any OpenAI-compatible /v1/embeddings
// endpoint (Ollama, OpenAI, etc.); FakeEmbedder is provided for tests and
// development with no external dependencies.
//
// **invariant:** Embed returns exactly len(texts) vectors, each of length Dims,
// or a non-nil error.
package embed

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// Dims is the embedding width of jina-embeddings-v2-base-code. It stays
// ≤ 2000 deliberately: that is pgvector's index ceiling, and keeping under
// it leaves a future move of the vector store into Postgres open.
const Dims = 768

// Embedder converts a batch of strings into L2-normalised embedding vectors.
//
// **invariant:** len(result) == len(texts) on success; each result[i] has
// length Dims.
type Embedder interface {
	Embed(texts []string) ([][]float32, error)
}

// FakeEmbedder produces deterministic pseudo-random unit vectors derived from
// the SHA-256 hash of each input string. It is useful for integration tests
// and development without the ONNX Runtime shared library.
//
// **invariant:** Embed always returns len(texts) vectors of length Dims without
// error, each L2-normalised to unit length.
type FakeEmbedder struct{}

func (FakeEmbedder) Embed(texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = fakeVector(t)
	}
	return out, nil
}

// fakeVector produces a deterministic unit vector by seeding floats from the
// SHA-256 digest of the input, then L2-normalising.
func fakeVector(text string) []float32 {
	h := sha256.Sum256([]byte(text))
	// Expand the 32-byte hash to Dims floats by cycling through it.
	v := make([]float32, Dims)
	for i := range v {
		// Each pair of bytes in the repeated digest gives one float seed.
		byteIdx := (i * 2) % 32
		seed := binary.LittleEndian.Uint16(h[byteIdx : byteIdx+2])
		v[i] = float32(seed)/65535.0*2 - 1 // map [0,65535] → [-1,1]
	}
	return l2Normalize(v)
}

func l2Normalize(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return v
	}
	norm := float32(math.Sqrt(sum))
	for i := range v {
		v[i] /= norm
	}
	return v
}

// HTTPEmbedder calls any OpenAI-compatible /v1/embeddings endpoint —
// Ollama, OpenAI, a local proxy, etc. — to produce dense vectors.
//
// The model behind the endpoint must match the in-process one so both paths
// write comparable vectors: jina-embeddings-v2-base-code, 768-dim.
//
// Prefer ONNXEmbedder, which runs those weights in-process with nothing to keep
// in step. When an endpoint is the only option, cmd/embedserve serves this
// package's own embedder over exactly this protocol. For Ollama the model is
// published as "unclemusclez/jina-embeddings-v2-base-code" — note that the
// "jina/…" namespace does not exist, and `ollama pull` exits 0 after failing to
// find it, so a wrong name here goes unnoticed until relevance is quietly
// broken.
//
// **invariant:** Embed returns exactly len(texts) vectors of length Dims
// or a non-nil error; vectors are L2-normalised by the upstream model.
type HTTPEmbedder struct {
	endpoint string // base URL, e.g. "http://localhost:11434"
	model    string // model name, e.g. "jina/jina-embeddings-v2-base-code"
	client   *http.Client
}

// NewHTTPEmbedder returns an HTTPEmbedder targeting the given endpoint and
// model. endpoint should not have a trailing slash.
func NewHTTPEmbedder(endpoint, model string) *HTTPEmbedder {
	return NewHTTPEmbedderTimeout(endpoint, model, 60*time.Second)
}

// NewHTTPEmbedderTimeout is NewHTTPEmbedder with an explicit per-request
// timeout. The query path keeps the 60 s default; a remote indexing lane
// posts batches of 32 chunks and gets longer.
func NewHTTPEmbedderTimeout(endpoint, model string, timeout time.Duration) *HTTPEmbedder {
	return &HTTPEmbedder{
		endpoint: strings.TrimRight(endpoint, "/"),
		model:    model,
		client:   &http.Client{Timeout: timeout},
	}
}

// Endpoint returns the base URL this embedder posts to, so startup and
// query-time errors can name the endpoint they probed without reaching
// into the struct.
func (e *HTTPEmbedder) Endpoint() string { return e.endpoint }

func (e *HTTPEmbedder) Embed(texts []string) ([][]float32, error) {
	reqBody, err := json.Marshal(struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{Model: e.model, Input: texts})
	if err != nil {
		return nil, fmt.Errorf("embed: marshal request: %w", err)
	}

	resp, err := e.client.Post(e.endpoint+"/v1/embeddings", "application/json", bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("%w: POST %s/v1/embeddings: %w", ErrUnreachable, e.endpoint, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%w: read response from %s: %w", ErrUnreachable, e.endpoint, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: server at %s returned %d: %s", ErrMisconfigured, e.endpoint, resp.StatusCode, snippet(body))
	}

	var parsed struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
			Index     int       `json:"index"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("%w: decode response from %s: %w", ErrMisconfigured, e.endpoint, err)
	}
	if len(parsed.Data) != len(texts) {
		return nil, fmt.Errorf("%w: expected %d embeddings from %s, got %d", ErrMisconfigured, len(texts), e.endpoint, len(parsed.Data))
	}

	// OpenAI spec says data is ordered by index, but sort defensively.
	out := make([][]float32, len(texts))
	for _, d := range parsed.Data {
		if d.Index < 0 || d.Index >= len(out) {
			return nil, fmt.Errorf("%w: out-of-range index %d in response from %s", ErrMisconfigured, d.Index, e.endpoint)
		}
		if len(d.Embedding) != Dims {
			return nil, fmt.Errorf("%w: model at %s returned %d dims, expected %d", ErrMisconfigured, e.endpoint, len(d.Embedding), Dims)
		}
		out[d.Index] = d.Embedding
	}
	return out, nil
}

// snippet returns the first 200 bytes of a response body for error
// messages: enough to identify a llama-server "--embeddings" hint or a
// proxy's HTML page, without dumping kilobytes into the log.
func snippet(b []byte) string {
	if len(b) > 200 {
		b = b[:200]
	}
	return string(b)
}

// CanonicalModel reduces a model reference to the weights it names, dropping
// the registry namespace and the tag.
//
// The same weights are published under different names — an Ollama repo path
// ("unclemusclez/jina-embeddings-v2-base-code:latest"), a bare model id, a
// local ONNX directory — and a client comparing its precomputed corpus against
// ours is asking "is this the same vector space", not "did you spell it the
// same way". Comparing raw references would make identical spaces look
// incomparable and silently drop callers to a fallback.
func CanonicalModel(ref string) string {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		ref = ref[i+1:]
	}
	if i := strings.IndexByte(ref, ':'); i >= 0 {
		ref = ref[:i]
	}
	return strings.ToLower(strings.TrimSpace(ref))
}
