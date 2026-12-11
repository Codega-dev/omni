// Command embedserve serves the search plugin's own embedder over an
// OpenAI-compatible /v1/embeddings endpoint, backed by ONNX Runtime on the CPU.
//
// It exists so that producing vectors does not require the things producing
// vectors used to require. The plugin's embedder is reachable only from inside
// the plugin, which meant anyone who needed a vector in the same space — most
// concretely garnish, which compiles a corpus of page-template descriptions
// into its binary — had to stand up Ollama beside it and trust that the two
// were running the same weights. Ollama also wants a GPU, and a GPU that is
// busy is a corpus that cannot be rebuilt.
//
// Running the plugin's own embedder removes both problems at once: the vectors
// are produced by the same tokenizer and the same graph that will answer
// search.embed at query time, so "is this the same vector space" stops being a
// question of configuration, and inference is on the CPU, so nothing has to be
// evicted first. It takes seconds per batch rather than milliseconds, which is
// irrelevant for a build-time corpus and is why this is not the query path.
//
// Usage:
//
//	embedserve -model-dir ~/models/jina-embeddings-v2-base-code [-ort-lib PATH] [-addr :8077]
//
// The model directory needs model_quantized.onnx (or model_fp16.onnx /
// model.onnx) and tokenizer.json, both from
// https://huggingface.co/jinaai/jina-embeddings-v2-base-code.
//
// Requires a cgo-enabled build and the ONNX Runtime shared library; pass
// -ort-lib if it is not in a standard location.
//
// The runtime has to be new enough for the Go binding's ORT API version, and an
// old one fails at startup with "Error setting ORT API base" rather than
// anything mentioning versions — onnxruntime_go v1.31 wants API 26, which means
// ONNX Runtime 1.26 or later. Releases are at
// https://github.com/microsoft/onnxruntime/releases (onnxruntime-linux-x64-*.tgz).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"time"

	"example.com/omni-plugin-search/internal/embed"
)

// maxTexts bounds one request. It matches the cap search.embed enforces, so a
// client that works against one works against the other.
const maxTexts = 64

func main() {
	modelDir := flag.String("model-dir", "",
		"directory holding the ONNX model and tokenizer.json")
	ortLib := flag.String("ort-lib", "",
		"ONNX Runtime shared library (default: search the standard locations)")
	addr := flag.String("addr", ":8077", "listen address")
	model := flag.String("model", "jina-embeddings-v2-base-code",
		"model name reported to clients; they compare it canonically to decide whether their vectors are comparable")
	flag.Parse()

	if *modelDir == "" {
		log.Fatal("embedserve: -model-dir is required")
	}
	embedder, err := embed.NewONNXEmbedder(*modelDir, *ortLib)
	if err != nil {
		log.Fatalf("embedserve: %v", err)
	}

	// Embed once at startup rather than lazily. The session is built on first
	// use, and a model directory that is missing a file or an ONNX Runtime that
	// will not load should fail here, where the operator is watching, not on
	// the first request minutes later.
	start := time.Now()
	probe, err := embedder.Embed([]string{"warm up"})
	if err != nil {
		log.Fatalf("embedserve: model failed to load from %s: %v", *modelDir, err)
	}
	log.Printf("embedserve: %s loaded from %s (%d dims, %s)",
		*model, *modelDir, len(probe[0]), time.Since(start).Round(time.Millisecond))

	srv := &server{embedder: embedder, model: *model}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/embeddings", srv.embeddings)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "ok %s\n", srv.model)
	})

	log.Printf("embedserve: listening on %s", *addr)
	// No read timeout: a large batch on a CPU can take minutes, and cutting a
	// client off mid-inference would look like a corrupt corpus rather than a
	// timeout.
	httpSrv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	if err := httpSrv.ListenAndServe(); err != nil {
		log.Fatalf("embedserve: %v", err)
	}
}

type server struct {
	embedder embed.Embedder
	model    string
}

// request is the OpenAI embeddings request. Input accepts a bare string as well
// as a list, which is what the API allows and what clients send.
type request struct {
	Model string          `json:"model"`
	Input json.RawMessage `json:"input"`
}

type datum struct {
	Object    string    `json:"object"`
	Index     int       `json:"index"`
	Embedding []float32 `json:"embedding"`
}

type response struct {
	Object string  `json:"object"`
	Model  string  `json:"model"`
	Data   []datum `json:"data"`
}

func (s *server) embeddings(w http.ResponseWriter, r *http.Request) {
	var req request
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, http.StatusBadRequest, "decode request: %v", err)
		return
	}
	texts, err := parseInput(req.Input)
	if err != nil {
		httpError(w, http.StatusBadRequest, "%v", err)
		return
	}
	if len(texts) == 0 {
		httpError(w, http.StatusBadRequest, "input is empty")
		return
	}
	if len(texts) > maxTexts {
		httpError(w, http.StatusBadRequest, "input has %d texts, limit is %d", len(texts), maxTexts)
		return
	}

	vectors, err := s.embedder.Embed(texts)
	if err != nil {
		httpError(w, http.StatusInternalServerError, "embed: %v", err)
		return
	}

	out := response{Object: "list", Model: s.model, Data: make([]datum, len(vectors))}
	for i, v := range vectors {
		out.Data[i] = datum{Object: "embedding", Index: i, Embedding: v}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		log.Printf("embedserve: write response: %v", err)
	}
}

// parseInput accepts either spelling of the OpenAI input field.
func parseInput(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("request has no input field")
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list, nil
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		return []string{one}, nil
	}
	return nil, fmt.Errorf("input must be a string or an array of strings")
}

func httpError(w http.ResponseWriter, code int, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": "invalid_request_error"},
	})
}
