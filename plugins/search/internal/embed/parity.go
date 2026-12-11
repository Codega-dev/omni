package embed

import (
	"fmt"
	"math"
	"strings"
)

// ParityThreshold is the mean cosine similarity below which two embedders are
// taken to produce different vector spaces (wrong model, pooling or
// normalization), not the same space at a different quantization.
const ParityThreshold = 0.90

// parityLongInput is about 3,500 characters, past what a truncating runtime
// keeps, so two embedders that cut a long chunk at different lengths score
// lower on it than on the short inputs.
var parityLongInput = strings.Repeat(
	"// reconcile walks the pending entries in order and applies each one to the "+
		"ledger, skipping entries whose account is frozen, and reports how many "+
		"were applied so the caller can decide whether another pass is needed.\n", 16)

// parityProbes is the fixed probe set Parity embeds: one input of each shape
// the corpus holds, plus the long one. Fixed so a score is comparable between
// runs and never a function of caller data.
var parityProbes = []string{
	"how do I retry a failed request with exponential backoff?",
	"func (s *Store) Get(ctx context.Context, id string) (*Item, error) {\n\titem, ok := s.items[id]\n\tif !ok {\n\t\treturn nil, ErrNotFound\n\t}\n\treturn item, nil\n}",
	"## Configuration\n\nThe server reads its settings from an ini file at startup. Values that are not set fall back to the defaults listed below, and a malformed value is reported at startup rather than ignored.",
	"| name | type | default |\n|------|------|---------|\n| timeout | duration | 30s |\n| retries | int | 3 |\n| verbose | bool | false |",
	"SELECT repo_id, count(*) FROM search_chunks WHERE embedding IS NULL GROUP BY repo_id ORDER BY 2 DESC;",
	"The quick brown fox jumps over the lazy dog while the committee deliberates the budget.",
	"type Config struct {\n\tEndpoint string\n\tWorkers  int\n\tTimeout  time.Duration\n}",
	parityLongInput,
}

// Parity embeds the same fixed probe set with both embedders and returns the
// mean and the minimum cosine similarity between corresponding vectors. 1.0
// means identical vectors; an int8 ONNX model against a GGUF of the same
// weights lands near it, a different model lands far below. An error from
// either embedder is returned unchanged so the caller can tell unreachable
// from misconfigured.
func Parity(reference, candidate Embedder) (mean, min float64, err error) {
	ref, err := reference.Embed(parityProbes)
	if err != nil {
		return 0, 0, fmt.Errorf("parity: reference embedder: %w", err)
	}
	cand, err := candidate.Embed(parityProbes)
	if err != nil {
		return 0, 0, err
	}
	if len(ref) != len(parityProbes) || len(cand) != len(parityProbes) {
		return 0, 0, fmt.Errorf("%w: parity: got %d and %d vectors for %d probes",
			ErrMisconfigured, len(ref), len(cand), len(parityProbes))
	}
	min = 1
	for i := range parityProbes {
		c := cosine(ref[i], cand[i])
		mean += c
		if c < min {
			min = c
		}
	}
	return mean / float64(len(parityProbes)), min, nil
}

func cosine(a, b []float32) float64 {
	var dot, na, nb float64
	for i := range a {
		if i >= len(b) {
			break
		}
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
