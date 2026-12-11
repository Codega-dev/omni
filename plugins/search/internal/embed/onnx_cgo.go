//go:build cgo

package embed

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"

	ort "github.com/yalue/onnxruntime_go"
)

// ortLibPaths returns the shared-library locations to try when no library
// path is configured, most likely first.
//
// The constraint on this file is cgo, not an operating system: ONNX Runtime
// ships for all three desktop platforms, and gating the embedder to Linux only
// meant a developer on Windows or macOS had no way to embed except by standing
// up Ollama. What actually decides the matter is whether the build has a C
// toolchain, which is what the build tag now says.
func ortLibPaths() []string {
	switch runtime.GOOS {
	case "windows":
		return []string{
			`C:\onnxruntime\lib\onnxruntime.dll`,
			`C:\Program Files\onnxruntime\lib\onnxruntime.dll`,
			"onnxruntime.dll", // alongside the binary, or on PATH
		}
	case "darwin":
		return []string{
			"/opt/homebrew/lib/libonnxruntime.dylib", // Apple silicon
			"/usr/local/lib/libonnxruntime.dylib",    // Intel
		}
	default:
		return []string{
			"/usr/lib64/libonnxruntime.so",                // RHEL/Fedora/CentOS (x86_64)
			"/usr/lib/libonnxruntime.so",                  // Debian/Ubuntu
			"/usr/lib/x86_64-linux-gnu/libonnxruntime.so", // Ubuntu multiarch
			"/usr/local/lib/libonnxruntime.so",            // manual install
		}
	}
}

// modelFileCandidates are tried in order inside ModelDir. Quantized first:
// on CPU it is ~4x smaller and faster than fp32 at negligible retrieval
// quality cost, and it is the variant the download instructions name.
var modelFileCandidates = []string{"model_quantized.onnx", "model_fp16.onnx", "model.onnx"}

// modelDownloadURL is where the model files live; startup errors cite it so
// a missing-model failure is self-explaining.
const modelDownloadURL = "https://huggingface.co/jinaai/jina-embeddings-v2-base-code" +
	" (onnx/model_quantized.onnx and tokenizer.json)"

// ort environment is process-global; initialise it exactly once.
var (
	ortOnce sync.Once
	ortErr  error
)

// ONNXEmbedder runs jina-embeddings-v2-base-code in-process via ONNX
// Runtime (CGo). No network call: a query embed costs one CPU inference
// (tens to hundreds of ms), which is what keeps interactive search under
// its latency budget.
//
// Required files in ModelDir (download from the URL in the startup error):
//   - model_quantized.onnx (or model_fp16.onnx / model.onnx)
//   - tokenizer.json — HuggingFace byte-level BPE definition
//
// The model's actual input set is read from the file at init: exports of
// this architecture differ in whether token_type_ids exists, so the
// session feeds exactly the inputs the graph declares rather than a
// hardcoded triple. Sequences are dynamic (ALiBi — no position table):
// each batch pads to its own longest row, not a fixed maximum.
//
// Set ORT_LIB_PATH to override the default search for libonnxruntime.so.
//
// **invariant:** once ensureInit succeeds, Embed is safe for concurrent use.
type ONNXEmbedder struct {
	ModelDir string
	// ORTLibPath is the ONNX Runtime shared library (the ORT_LIB_PATH ini
	// key); empty searches ortLibPaths.
	ORTLibPath string

	once       sync.Once
	tok        *BPETokenizer
	session    *ort.DynamicAdvancedSession
	inputNames []string // as declared by the graph, order preserved
	outputName string
	initErr    error
}

// NewONNXEmbedder validates that the required model files exist and returns
// an Embedder whose ONNX session is created lazily on the first Embed call.
func NewONNXEmbedder(modelDir, ortLibPath string) (Embedder, error) {
	if modelDir == "" {
		return nil, fmt.Errorf("embed: model directory not configured")
	}
	if _, err := os.Stat(filepath.Join(modelDir, "tokenizer.json")); err != nil {
		return nil, fmt.Errorf("embed: tokenizer.json not found in %s (download from %s): %w",
			modelDir, modelDownloadURL, err)
	}
	if _, err := findModelFile(modelDir); err != nil {
		return nil, err
	}
	return &ONNXEmbedder{ModelDir: modelDir, ORTLibPath: ortLibPath}, nil
}

func findModelFile(dir string) (string, error) {
	for _, name := range modelFileCandidates {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("embed: no model file (%v) in %s (download from %s)",
		modelFileCandidates, dir, modelDownloadURL)
}

func (o *ONNXEmbedder) ensureInit() error {
	o.once.Do(func() {
		libPath := o.ORTLibPath
		if libPath == "" {
			for _, p := range ortLibPaths() {
				if _, err := os.Stat(p); err == nil {
					libPath = p
					break
				}
			}
		}
		if libPath == "" {
			o.initErr = fmt.Errorf("embed: ONNX Runtime shared library not found in %v; "+
				"install onnxruntime or set ORT_LIB_PATH in the plugin ini", ortLibPaths())
			return
		}

		// SetSharedLibraryPath must be called before InitializeEnvironment.
		ort.SetSharedLibraryPath(libPath)

		// ORT environment is a singleton; the first embedder to init wins.
		ortOnce.Do(func() {
			ortErr = ort.InitializeEnvironment()
		})
		if ortErr != nil {
			o.initErr = fmt.Errorf("embed: ort init: %w", ortErr)
			return
		}

		tok, err := NewBPETokenizer(filepath.Join(o.ModelDir, "tokenizer.json"))
		if err != nil {
			o.initErr = err
			return
		}
		o.tok = tok

		modelPath, err := findModelFile(o.ModelDir)
		if err != nil {
			o.initErr = err
			return
		}

		inputs, outputs, err := ort.GetInputOutputInfo(modelPath)
		if err != nil {
			o.initErr = fmt.Errorf("embed: inspect %s: %w", modelPath, err)
			return
		}
		if len(outputs) == 0 {
			o.initErr = fmt.Errorf("embed: %s declares no outputs", modelPath)
			return
		}
		for _, in := range inputs {
			switch in.Name {
			case "input_ids", "attention_mask", "token_type_ids":
				o.inputNames = append(o.inputNames, in.Name)
			default:
				o.initErr = fmt.Errorf("embed: %s has unsupported input %q", modelPath, in.Name)
				return
			}
		}
		// Prefer last_hidden_state when present; some exports also expose a
		// pooled output whose pooling we don't control — mean pooling here
		// keeps parity with the model card's instructions.
		o.outputName = outputs[0].Name
		for _, out := range outputs {
			if out.Name == "last_hidden_state" {
				o.outputName = out.Name
				break
			}
		}

		opts, err := sessionOptions()
		if err != nil {
			o.initErr = err
			return
		}
		// ORT copies the options into the session, so the session outlives them.
		defer opts.Destroy()

		session, err := ort.NewDynamicAdvancedSession(modelPath, o.inputNames, []string{o.outputName}, opts)
		if err != nil {
			o.initErr = fmt.Errorf("embed: create ONNX session: %w", err)
			return
		}
		o.session = session
	})
	return o.initErr
}

// intraOpThreads / interOpThreads bound ORT's own thread pools. Left to ORT
// they default to the core count, which on a 24-core host meant 49 threads
// each carrying its own scratch — parallelism the plugin never cashes in,
// since it spends ~1% of its life inside an inference and one Run at the
// batch sizes here already saturates the machine.
const (
	intraOpThreads = 4
	interOpThreads = 1
)

// sessionOptions builds the session configuration. Two of these settings are
// the difference between a ~300 MB process and a ~3 GB one:
//
// ORT's default CPU allocator is a BFC arena that grows to the high-water mark
// of concurrent activation memory and never returns it to the OS. Measured on
// this model, a single Run took RSS from 233 MB to 2 GB and held it — invisible
// to Go's GC, since none of it is on the Go heap. The plugin embeds in bursts
// separated by minutes of idle, so an allocator tuned to keep peak capacity
// resident is exactly the wrong trade: it buys allocation speed we never use
// and holds gigabytes we do not.
//
// Memory patterns are disabled for the same reason — the optimisation caches a
// planned allocation layout keyed on shape, and every batch here has a
// different sequence length, so it accumulates plans instead of reusing them.
func sessionOptions() (*ort.SessionOptions, error) {
	opts, err := ort.NewSessionOptions()
	if err != nil {
		return nil, fmt.Errorf("embed: session options: %w", err)
	}
	fail := func(what string, err error) error {
		opts.Destroy()
		return fmt.Errorf("embed: %s: %w", what, err)
	}
	if err := opts.SetCpuMemArena(false); err != nil {
		return nil, fail("disable cpu mem arena", err)
	}
	if err := opts.SetMemPattern(false); err != nil {
		return nil, fail("disable mem pattern", err)
	}
	if err := opts.SetIntraOpNumThreads(intraOpThreads); err != nil {
		return nil, fail("set intra-op threads", err)
	}
	if err := opts.SetInterOpNumThreads(interOpThreads); err != nil {
		return nil, fail("set inter-op threads", err)
	}
	return opts, nil
}

// embedBatch caps how many rows one ONNX Run sees. Callers pass a whole
// document's chunks at once, and transformer activation memory scales with
// batch × seq² — a large source file as a single inference can reach
// gigabytes, which inside a memory-capped WSL VM (with sweep workers
// multiplying it) has taken the whole VM down. Sub-batching bounds the
// envelope without changing any vector: rows attend only to themselves and
// mean-pool over their own mask, and per-sub-batch padding only shrinks.
const embedBatch = 2

// embedConcurrency bounds how many Runs are in flight process-wide.
//
// Nothing above this point bounds them: sources each sweep on their own ticker
// and each sweep runs its own pool of workers, so N sources × syncWorkers()
// inferences could overlap — 40 of them on a five-source install, each holding
// its own activation scratch. There is no throughput to lose by serialising
// them, because ORT already parallelises a single Run across intraOpThreads;
// concurrent Runs were contending for the same cores while multiplying the
// memory envelope by their number.
const embedConcurrency = 2

// embedSem is process-wide rather than per-embedder deliberately: the resource
// being rationed is the machine's memory, not any one embedder's session.
var embedSem = make(chan struct{}, embedConcurrency)

// Embed tokenizes texts, runs ONNX inference, mean-pools the last hidden
// state, and returns one L2-normalised Dims-length vector per input.
func (o *ONNXEmbedder) Embed(texts []string) ([][]float32, error) {
	if err := o.ensureInit(); err != nil {
		return nil, err
	}
	if len(texts) == 0 {
		return nil, nil
	}

	rows := o.tok.Encode(texts)

	// Group rows of similar length before batching. A batch pads every row to
	// its longest, and the cost of that padding is quadratic, so pairing one
	// 600-token chunk with a 40-token one costs the same as two 600-token
	// ones. Sorting by length first keeps padding near the minimum. No vector
	// moves as a result: a row attends only to itself and mean-pools over its
	// own mask, so what changes is the padding, not the arithmetic.
	order := make([]int, len(rows))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		return len(rows[order[a]]) < len(rows[order[b]])
	})

	out := make([][]float32, len(rows))
	for start := 0; start < len(order); start += embedBatch {
		idxs := order[start:min(start+embedBatch, len(order))]
		vecs, err := o.runBatch(rows, idxs)
		if err != nil {
			return nil, err
		}
		for i, id := range idxs {
			out[id] = vecs[i]
		}
	}
	return out, nil
}

// runBatch embeds the rows named by idxs in a single ONNX Run, holding a slot
// in embedSem for the duration.
func (o *ONNXEmbedder) runBatch(rows [][]int64, idxs []int) ([][]float32, error) {
	embedSem <- struct{}{}
	defer func() { <-embedSem }()

	batch := len(idxs)
	seqLen := 0
	for _, id := range idxs {
		seqLen = max(seqLen, len(rows[id]))
	}

	ids := make([]int64, batch*seqLen)
	masks := make([]int64, batch*seqLen)
	for i, id := range idxs {
		r := rows[id]
		base := i * seqLen
		for j := range ids[base : base+seqLen] {
			if j < len(r) {
				ids[base+j] = r[j]
				masks[base+j] = 1
			} else {
				ids[base+j] = o.tok.PadID()
			}
		}
	}

	shape2D := ort.NewShape(int64(batch), int64(seqLen))
	tensorFor := func(name string) ([]int64, error) {
		switch name {
		case "input_ids":
			return ids, nil
		case "attention_mask":
			return masks, nil
		case "token_type_ids":
			return make([]int64, batch*seqLen), nil // single-sentence: all zero
		}
		return nil, fmt.Errorf("embed: no data for input %q", name)
	}

	inTensors := make([]ort.ArbitraryTensor, 0, len(o.inputNames))
	for _, name := range o.inputNames {
		data, err := tensorFor(name)
		if err != nil {
			return nil, err
		}
		t, err := ort.NewTensor(shape2D, data)
		if err != nil {
			return nil, fmt.Errorf("embed: %s tensor: %w", name, err)
		}
		defer t.Destroy()
		inTensors = append(inTensors, t)
	}

	outData := make([]float32, batch*seqLen*Dims)
	tOut, err := ort.NewTensor(ort.NewShape(int64(batch), int64(seqLen), int64(Dims)), outData)
	if err != nil {
		return nil, fmt.Errorf("embed: output tensor: %w", err)
	}
	defer tOut.Destroy()

	if err := o.session.Run(inTensors, []ort.ArbitraryTensor{tOut}); err != nil {
		return nil, fmt.Errorf("embed: inference: %w", err)
	}

	hidden := tOut.GetData() // flat [batch × seqLen × Dims]
	result := make([][]float32, batch)
	for i := range result {
		result[i] = l2Normalize(meanPool(hidden, masks, i, seqLen))
	}
	return result, nil
}

// meanPool returns the attention-mask-weighted mean of the token embeddings
// for sample i. hidden is flat row-major [batch × seqLen × Dims].
func meanPool(hidden []float32, masks []int64, i, seqLen int) []float32 {
	pooled := make([]float32, Dims)
	var count float32
	base := i * seqLen * Dims
	maskBase := i * seqLen
	for s := 0; s < seqLen; s++ {
		if masks[maskBase+s] == 0 {
			continue
		}
		count++
		off := base + s*Dims
		for d := 0; d < Dims; d++ {
			pooled[d] += hidden[off+d]
		}
	}
	if count > 0 {
		for d := range pooled {
			pooled[d] /= count
		}
	}
	return pooled
}
