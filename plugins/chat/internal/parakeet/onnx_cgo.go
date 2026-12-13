//go:build cgo

package parakeet

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	ort "github.com/yalue/onnxruntime_go"
)

// ModelDownloadURL is cited in every startup error, so a missing-model failure
// explains its own fix.
const ModelDownloadURL = "https://huggingface.co/nvidia/parakeet-tdt-0.6b-v3" +
	" (encoder.onnx, decoder.onnx, joiner.onnx, tokens.txt — the sherpa-onnx export)"

// graphNames are the three ONNX graphs a transducer needs, in the order they
// are loaded.
var graphNames = []string{"encoder", "decoder", "joiner"}

// graphSuffixes are tried in order for each graph. Quantized first: the int8
// export is what the sherpa-onnx bundles ship and what this plugin is for —
// on a CPU it is several times smaller and faster than float at negligible
// accuracy cost.
var graphSuffixes = []string{".int8.onnx", ".onnx", ".fp16.onnx"}

// findGraph locates one graph in a model directory, accepting any of the
// quantisation suffixes an export may use.
func findGraph(dir, name string) (string, error) {
	for _, suffix := range graphSuffixes {
		p := filepath.Join(dir, name+suffix)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("parakeet: no %s graph (%v) in %s (download from %s)",
		name, graphSuffixes, dir, ModelDownloadURL)
}

// ortLibPaths returns the shared-library locations to try when no library
// path is configured. The constraint on this file is cgo rather than an operating system:
// ONNX Runtime ships for all three desktop platforms, and what decides the
// matter is whether the build has a C toolchain.
func ortLibPaths() []string {
	switch runtime.GOOS {
	case "windows":
		return []string{
			`C:\onnxruntime\lib\onnxruntime.dll`,
			`C:\Program Files\onnxruntime\lib\onnxruntime.dll`,
			"onnxruntime.dll",
		}
	case "darwin":
		return []string{
			"/opt/homebrew/lib/libonnxruntime.dylib",
			"/usr/local/lib/libonnxruntime.dylib",
		}
	default:
		return []string{
			"/usr/lib64/libonnxruntime.so",
			"/usr/lib/libonnxruntime.so",
			"/usr/lib/x86_64-linux-gnu/libonnxruntime.so",
			"/usr/local/lib/libonnxruntime.so",
		}
	}
}

// The ORT environment is process-global; initialise it exactly once.
var (
	ortOnce sync.Once
	ortErr  error
)

// Model is a loaded Parakeet TDT transducer: three ONNX graphs plus the token
// table and feature extractor that feed them.
//
// **invariant:** after New returns without error, every field is set and
// Transcribe is safe for concurrent use — ORT sessions are thread-safe and
// each call allocates its own tensors.
type Model struct {
	dir       string
	tokens    *tokenTable
	feats     *featureExtractor
	durations []int

	encoder *graph
	decoder *graph
	joiner  *graph

	// stateShapes are the decoder's LSTM state tensor shapes, read from the
	// graph so an export with a different layer count or hidden width works
	// without a code change.
	stateShapes []ort.Shape
}

// New loads a model directory. It reads the graphs' declared shapes rather
// than assuming an export's layout, because NeMo exports differ between
// versions and a wrong guess would not fail — it would transcribe noise.
// ortLibPath is the ONNX Runtime shared library (the ORT_LIB_PATH ini key);
// empty searches ortLibPaths.
func New(modelDir, ortLibPath string) (*Model, error) {
	if modelDir == "" {
		return nil, fmt.Errorf("parakeet: model directory not configured")
	}
	paths := make(map[string]string, len(graphNames))
	for _, name := range graphNames {
		p, err := findGraph(modelDir, name)
		if err != nil {
			return nil, err
		}
		paths[name] = p
	}
	if _, err := os.Stat(filepath.Join(modelDir, "tokens.txt")); err != nil {
		return nil, fmt.Errorf("parakeet: tokens.txt not found in %s (download from %s): %w",
			modelDir, ModelDownloadURL, err)
	}
	if err := initORT(ortLibPath); err != nil {
		return nil, err
	}

	rawTokens, err := os.ReadFile(filepath.Join(modelDir, "tokens.txt"))
	if err != nil {
		return nil, fmt.Errorf("parakeet: read tokens.txt: %w", err)
	}
	tokens, err := parseTokens(string(rawTokens))
	if err != nil {
		return nil, fmt.Errorf("parakeet: %w", err)
	}

	m := &Model{dir: modelDir, tokens: tokens}
	if m.encoder, err = openGraph(paths["encoder"]); err != nil {
		return nil, err
	}
	if m.decoder, err = openGraph(paths["decoder"]); err != nil {
		m.Close()
		return nil, err
	}
	if m.joiner, err = openGraph(paths["joiner"]); err != nil {
		m.Close()
		return nil, err
	}

	numMels, err := m.encoderMelCount()
	if err != nil {
		m.Close()
		return nil, err
	}
	m.feats = newFeatureExtractor(numMels)

	if err := m.readDurations(); err != nil {
		m.Close()
		return nil, err
	}
	m.readStateShapes()
	return m, nil
}

func initORT(libPath string) error {
	if libPath == "" {
		for _, p := range ortLibPaths() {
			if _, err := os.Stat(p); err == nil {
				libPath = p
				break
			}
		}
	}
	if libPath == "" {
		return fmt.Errorf("parakeet: ONNX Runtime shared library not found in %v; "+
			"install onnxruntime or set ORT_LIB_PATH in the plugin ini", ortLibPaths())
	}
	// SetSharedLibraryPath must precede InitializeEnvironment.
	ort.SetSharedLibraryPath(libPath)
	ortOnce.Do(func() { ortErr = ort.InitializeEnvironment() })
	if ortErr != nil {
		return fmt.Errorf("parakeet: ort init: %w", ortErr)
	}
	return nil
}

// Describe names the model for the startup log.
func (m *Model) Describe() string {
	return fmt.Sprintf("parakeet-tdt (%d mel bins, %d tokens, durations %v) from %s",
		m.feats.numMels, len(m.tokens.pieces), m.durations, m.dir)
}

// Close releases the ONNX sessions.
func (m *Model) Close() {
	for _, g := range []*graph{m.encoder, m.decoder, m.joiner} {
		if g != nil {
			g.close()
		}
	}
}

// encoderMelCount reads the feature dimension from the encoder's declared
// input shape. NeMo exports the encoder as (batch, features, time), so the
// static middle axis is the mel count — reading it means an 80-bin and a
// 128-bin export both work without configuration.
func (m *Model) encoderMelCount() (int, error) {
	if len(m.encoder.inputs) == 0 {
		return 0, fmt.Errorf("parakeet: encoder.onnx declares no inputs\n%s", m.encoder.describe())
	}
	dims := m.encoder.inputs[0].Dimensions
	if len(dims) != 3 {
		return 0, fmt.Errorf("parakeet: encoder input %q has %d dimensions, want 3 (batch, features, time)\n%s",
			m.encoder.inputs[0].Name, len(dims), m.encoder.describe())
	}
	if dims[1] <= 0 {
		return 0, fmt.Errorf("parakeet: encoder input %q has a dynamic feature axis, so the mel count cannot be read from the graph; "+
			"use the sherpa-onnx export, whose encoder declares a fixed mel count\n%s", m.encoder.inputs[0].Name, m.encoder.describe())
	}
	return int(dims[1]), nil
}

// readDurations derives the TDT duration set from the joiner's output width.
// The joint layer emits blank+vocabulary scores followed by one score per
// duration, so whatever is left over after the token scores IS the duration
// count; the values themselves are the standard 0..n-1 stride set NeMo exports.
func (m *Model) readDurations() error {
	if len(m.joiner.outputs) == 0 {
		return fmt.Errorf("parakeet: joiner.onnx declares no outputs\n%s", m.joiner.describe())
	}
	dims := m.joiner.outputs[0].Dimensions
	width := int(dims[len(dims)-1])
	if width <= 0 {
		return fmt.Errorf("parakeet: joiner output %q has a dynamic last axis, so the duration count cannot be read from the graph\n%s",
			m.joiner.outputs[0].Name, m.joiner.describe())
	}
	n := width - (m.tokens.blank + 1)
	if n <= 0 {
		return fmt.Errorf("parakeet: joiner emits %d logits but tokens.txt declares %d tokens — "+
			"the model and token table do not belong to the same export\n%s",
			width, m.tokens.blank+1, m.joiner.describe())
	}
	m.durations = make([]int, n)
	for i := range m.durations {
		m.durations[i] = i
	}
	return nil
}

// readStateShapes records the decoder's LSTM state inputs so each
// transcription can allocate fresh zeroed states.
//
// The declared shapes carry dynamic axes — this export says [2 -1 640] for one
// state and [2 1 640] for the other, the -1 being the batch it will accept.
// A tensor cannot be allocated at a negative extent, so the batch is resolved
// to 1 here: this plugin transcribes one recording per call.
func (m *Model) readStateShapes() {
	for _, in := range m.decoder.inputs {
		if isStateInput(in.Name) {
			m.stateShapes = append(m.stateShapes, concreteShape(in.Dimensions))
		}
	}
}

// concreteShape replaces every dynamic axis with 1, giving a shape a tensor
// can actually be allocated at.
func concreteShape(dims ort.Shape) ort.Shape {
	out := make(ort.Shape, len(dims))
	for i, d := range dims {
		if d <= 0 {
			d = 1
		}
		out[i] = d
	}
	return out
}

// isStateInput recognises the decoder's recurrent state inputs. Exports name
// them inconsistently ("states.1", "input_states_1", "onnx::Slice_3"), so the
// test is deliberately loose; what makes it safe is that the token and length
// inputs are matched first by position.
func isStateInput(name string) bool {
	lower := strings.ToLower(name)
	return strings.Contains(lower, "state") || strings.Contains(lower, "slice")
}

// Transcribe runs the full pipeline: features, encoder, then the greedy TDT
// loop driving the prediction network and joiner.
func (m *Model) Transcribe(samples []float32) (Result, error) {
	if len(samples) == 0 {
		return Result{}, fmt.Errorf("parakeet: no audio to transcribe")
	}
	feats := m.feats.Extract(samples)
	if len(feats) == 0 {
		return Result{}, fmt.Errorf("parakeet: recording is shorter than one analysis window")
	}

	encFrames, err := m.encode(feats)
	if err != nil {
		return Result{}, err
	}
	toks, err := decodeTDT(encFrames, m.tokens.blank, m.durations, m.newState(), m.predict, m.join)
	if err != nil {
		return Result{}, err
	}
	ids := make([]int, len(toks))
	for i, tk := range toks {
		ids[i] = tk.id
	}
	// One encoder frame lasts the audio's length over this run's encoder frame
	// count; see wordsFromTokens.
	audioMS := float64(len(samples)) * 1000 / SampleRate
	return Result{
		Text:  m.tokens.decode(ids),
		Words: wordsFromTokens(m.tokens, toks, audioMS, len(encFrames)),
	}, nil
}

// encode runs the encoder over the whole utterance and returns its frames,
// time-major.
func (m *Model) encode(feats [][]float32) ([][]float32, error) {
	numMels := len(feats[0])
	frames := len(feats)

	// NeMo's encoder input is (batch, features, time) — mel-major — while the
	// extractor produces time-major rows, so this is the transpose.
	flat := make([]float32, numMels*frames)
	for t, row := range feats {
		for f, v := range row {
			flat[f*frames+t] = v
		}
	}
	audio, err := ort.NewTensor(ort.NewShape(1, int64(numMels), int64(frames)), flat)
	if err != nil {
		return nil, fmt.Errorf("parakeet: audio tensor: %w", err)
	}
	defer audio.Destroy()

	inputs := []ort.Value{audio}
	if len(m.encoder.inputs) > 1 {
		length, err := newLengthTensor(m.encoder.inputs[1].DataType, int64(frames))
		if err != nil {
			return nil, fmt.Errorf("parakeet: encoder length tensor: %w", err)
		}
		defer length.Destroy()
		inputs = append(inputs, length)
	}

	outputs := make([]ort.Value, len(m.encoder.outputs))
	if err := m.encoder.session.Run(inputs, outputs); err != nil {
		return nil, fmt.Errorf("parakeet: encoder: %w", err)
	}
	defer destroyAll(outputs)

	enc, ok := outputs[0].(*ort.Tensor[float32])
	if !ok {
		return nil, fmt.Errorf("parakeet: encoder output %q is not float32\n%s",
			m.encoder.outputs[0].Name, m.encoder.describe())
	}
	shape := enc.GetShape()
	if len(shape) != 3 {
		return nil, fmt.Errorf("parakeet: encoder returned a %d-dimensional output, want 3 (batch, dim, time)", len(shape))
	}
	dim, outFrames := int(shape[1]), int(shape[2])
	data := enc.GetData()

	// Back to time-major, one slice per frame, so the decode loop indexes by t.
	out := make([][]float32, outFrames)
	for t := range out {
		row := make([]float32, dim)
		for d := range row {
			row[d] = data[d*outFrames+t]
		}
		out[t] = row
	}
	return out, nil
}

// newState allocates zeroed LSTM states for one utterance.
func (m *Model) newState() any {
	states := make([][]float32, len(m.stateShapes))
	for i, shape := range m.stateShapes {
		n := int64(1)
		for _, d := range shape {
			n *= d
		}
		states[i] = make([]float32, n)
	}
	return states
}

// predict advances the prediction network by one token.
func (m *Model) predict(token int, state any) ([]float32, any, error) {
	states, _ := state.([][]float32)

	target, err := newTokenTensor(m.decoder.inputs[0].DataType, int64(token))
	if err != nil {
		return nil, nil, fmt.Errorf("parakeet: decoder target tensor: %w", err)
	}
	defer target.Destroy()

	inputs := []ort.Value{target}
	if len(m.decoder.inputs) > 1 && !isStateInput(m.decoder.inputs[1].Name) {
		length, err := newLengthTensor(m.decoder.inputs[1].DataType, 1)
		if err != nil {
			return nil, nil, fmt.Errorf("parakeet: decoder length tensor: %w", err)
		}
		defer length.Destroy()
		inputs = append(inputs, length)
	}
	for i, shape := range m.stateShapes {
		t, err := ort.NewTensor(shape, states[i])
		if err != nil {
			return nil, nil, fmt.Errorf("parakeet: decoder state tensor %d: %w", i, err)
		}
		defer t.Destroy()
		inputs = append(inputs, t)
	}

	outputs := make([]ort.Value, len(m.decoder.outputs))
	if err := m.decoder.session.Run(inputs, outputs); err != nil {
		return nil, nil, fmt.Errorf("parakeet: decoder: %w", err)
	}
	defer destroyAll(outputs)

	out, ok := outputs[0].(*ort.Tensor[float32])
	if !ok {
		return nil, nil, fmt.Errorf("parakeet: decoder output %q is not float32", m.decoder.outputs[0].Name)
	}
	// The prediction output is a single step, (batch, dim, 1) or (batch, 1,
	// dim); either way the payload is one dim-length vector.
	vec := append([]float32(nil), out.GetData()...)

	// The recurrent states are the LAST outputs, in the same order as the state
	// inputs — this export declares [outputs, prednet_lengths, states, 162].
	// Taking them by position rather than by "the float32 ones after the first"
	// keeps a lengths output that happens to be float from being carried
	// forward as recurrence.
	first := len(outputs) - len(m.stateShapes)
	if first < 1 {
		return nil, nil, fmt.Errorf("parakeet: decoder has %d outputs but %d state inputs\n%s",
			len(outputs), len(m.stateShapes), m.decoder.describe())
	}
	next := make([][]float32, 0, len(m.stateShapes))
	for i := first; i < len(outputs); i++ {
		st, ok := outputs[i].(*ort.Tensor[float32])
		if !ok {
			return nil, nil, fmt.Errorf("parakeet: decoder state output %q is not float32\n%s",
				m.decoder.outputs[i].Name, m.decoder.describe())
		}
		next = append(next, append([]float32(nil), st.GetData()...))
	}
	return vec, next, nil
}

// join scores one encoder frame against the current prediction output.
func (m *Model) join(enc, dec []float32) ([]float32, error) {
	encT, err := ort.NewTensor(ort.NewShape(1, int64(len(enc)), 1), append([]float32(nil), enc...))
	if err != nil {
		return nil, fmt.Errorf("parakeet: joiner encoder tensor: %w", err)
	}
	defer encT.Destroy()
	decT, err := ort.NewTensor(ort.NewShape(1, int64(len(dec)), 1), append([]float32(nil), dec...))
	if err != nil {
		return nil, fmt.Errorf("parakeet: joiner decoder tensor: %w", err)
	}
	defer decT.Destroy()

	outputs := make([]ort.Value, len(m.joiner.outputs))
	if err := m.joiner.session.Run([]ort.Value{encT, decT}, outputs); err != nil {
		return nil, fmt.Errorf("parakeet: joiner: %w", err)
	}
	defer destroyAll(outputs)

	out, ok := outputs[0].(*ort.Tensor[float32])
	if !ok {
		return nil, fmt.Errorf("parakeet: joiner output %q is not float32", m.joiner.outputs[0].Name)
	}
	return append([]float32(nil), out.GetData()...), nil
}

// graph is one loaded ONNX file with the input/output names and shapes it
// declares. Wiring is driven by what the graph says rather than by hardcoded
// names, because NeMo exports rename tensors between versions.
type graph struct {
	path    string
	session *ort.DynamicAdvancedSession
	inputs  []ort.InputOutputInfo
	outputs []ort.InputOutputInfo
}

func openGraph(path string) (*graph, error) {
	inputs, outputs, err := ort.GetInputOutputInfo(path)
	if err != nil {
		return nil, fmt.Errorf("parakeet: inspect %s: %w", path, err)
	}
	if len(inputs) == 0 || len(outputs) == 0 {
		return nil, fmt.Errorf("parakeet: %s declares %d inputs and %d outputs", path, len(inputs), len(outputs))
	}
	inNames := make([]string, len(inputs))
	for i, in := range inputs {
		inNames[i] = in.Name
	}
	outNames := make([]string, len(outputs))
	for i, out := range outputs {
		outNames[i] = out.Name
	}
	session, err := ort.NewDynamicAdvancedSession(path, inNames, outNames, nil)
	if err != nil {
		return nil, fmt.Errorf("parakeet: create session for %s: %w", path, err)
	}
	return &graph{path: path, session: session, inputs: inputs, outputs: outputs}, nil
}

func (g *graph) close() {
	if g.session != nil {
		g.session.Destroy()
	}
}

// describe renders the graph's declared signature. Every wiring error embeds
// it: when an export does not match what this code expects, the message has to
// carry enough to say how it differs, or the next person is reduced to
// guessing at tensor names.
func (g *graph) describe() string {
	var b strings.Builder
	fmt.Fprintf(&b, "  %s declares:\n", g.path)
	for _, in := range g.inputs {
		fmt.Fprintf(&b, "    input  %-24s %v\n", in.Name, in.Dimensions)
	}
	for _, out := range g.outputs {
		fmt.Fprintf(&b, "    output %-24s %v\n", out.Name, out.Dimensions)
	}
	return b.String()
}

// newLengthTensor builds a scalar-per-batch length input in whichever integer
// width the graph declared.
func newLengthTensor(dt ort.TensorElementDataType, v int64) (ort.Value, error) {
	shape := ort.NewShape(1)
	if dt == ort.TensorElementDataTypeInt32 {
		return ort.NewTensor(shape, []int32{int32(v)})
	}
	return ort.NewTensor(shape, []int64{v})
}

// newTokenTensor builds the decoder's (batch, 1) target input.
func newTokenTensor(dt ort.TensorElementDataType, v int64) (ort.Value, error) {
	shape := ort.NewShape(1, 1)
	if dt == ort.TensorElementDataTypeInt64 {
		return ort.NewTensor(shape, []int64{v})
	}
	return ort.NewTensor(shape, []int32{int32(v)})
}

func destroyAll(vs []ort.Value) {
	for _, v := range vs {
		if v != nil {
			v.Destroy()
		}
	}
}
