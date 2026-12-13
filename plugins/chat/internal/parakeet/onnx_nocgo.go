//go:build !cgo

package parakeet

import "fmt"

// ModelDownloadURL mirrors the cgo build's constant so callers can cite it in
// the same error regardless of how they were built.
const ModelDownloadURL = "https://huggingface.co/nvidia/parakeet-tdt-0.6b-v3" +
	" (encoder.onnx, decoder.onnx, joiner.onnx, tokens.txt — the sherpa-onnx export)"

// Model is unavailable in a cgo-free build: ONNX Runtime is a C library.
type Model struct{}

// New reports that this binary cannot run the model. It is an error rather
// than a silent fallback because a plugin that cannot transcribe must say so
// (it registers as needs-configuration) rather than return empty transcripts
// that read as the model hearing nothing.
func New(string, string) (*Model, error) {
	return nil, fmt.Errorf("parakeet: this binary was built without cgo, so ONNX Runtime is unavailable; " +
		"rebuild with CGO_ENABLED=1")
}

func (m *Model) Transcribe([]float32) (Result, error) {
	return Result{}, fmt.Errorf("parakeet: built without cgo")
}

func (m *Model) Describe() string { return "unavailable (built without cgo)" }

func (m *Model) Close() {}
