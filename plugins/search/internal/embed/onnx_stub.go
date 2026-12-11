//go:build !cgo

package embed

import "fmt"

// ONNXEmbedder needs cgo, which this build does not have. ONNX Runtime is a C
// library reached through cgo, so a CGO_ENABLED=0 build cannot call it whatever
// the platform. Build with CGO_ENABLED=1 and a C toolchain, or point
// EMBED_ENDPOINT at something that serves /v1/embeddings.
//
// **invariant:** Embed always returns a non-nil error in a cgo-free build.
type ONNXEmbedder struct {
	ModelDir   string
	ORTLibPath string
}

const noCGO = "embed: ONNX Runtime needs cgo; this binary was built with CGO_ENABLED=0 " +
	"(rebuild with CGO_ENABLED=1 and a C toolchain, or set EMBED_ENDPOINT)"

// NewONNXEmbedder always returns an error in a cgo-free build.
func NewONNXEmbedder(modelDir, ortLibPath string) (Embedder, error) {
	return nil, fmt.Errorf("%s", noCGO)
}

func (o *ONNXEmbedder) Embed(_ []string) ([][]float32, error) {
	return nil, fmt.Errorf("%s", noCGO)
}
