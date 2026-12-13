package parakeet

import "fmt"

// maxSymbolsPerFrame bounds how many tokens one encoder frame may emit before
// the loop advances anyway. A token-duration network CAN legitimately emit
// several symbols at one frame (duration 0 means "same frame, next symbol"),
// but an unbounded run is how a mis-fed model hangs rather than errors — a
// degenerate joiner that always predicts a symbol with duration 0 would spin
// forever on a one-second recording.
const maxSymbolsPerFrame = 10

// predictFn advances the prediction network by one emitted token, returning
// its output vector and the state to carry into the next call. state is opaque
// to the decode loop — the ONNX implementation carries LSTM tensors, tests
// carry whatever they like.
type predictFn func(token int, state any) (out []float32, next any, err error)

// joinFn scores one encoder frame against the current prediction output,
// returning the joint logits: blank+vocabulary scores followed by duration
// scores.
type joinFn func(enc, dec []float32) ([]float32, error)

// decodedToken is one token the decode loop emitted, with the timing a caller
// needs to say when it was spoken: frame is the index of the encoder frame the
// token was emitted at, duration the duration the joiner predicted for it (in
// encoder frames). See wordsFromTokens for how these become Word times.
type decodedToken struct {
	id       int
	frame    int
	duration int
}

// decodeTDT runs greedy token-and-duration decoding over encoder frames.
//
// TDT differs from plain RNN-T in that each step predicts a token AND how many
// encoder frames to skip. That is what makes Parakeet fast — it strides over
// silence instead of emitting a blank per frame — and it is also why the loop
// below advances by a predicted duration rather than by one.
//
// blank is the blank token's id; the vocabulary occupies ids [0, blank]. The
// joiner's logits are laid out as blank+1 token scores then len(durations)
// duration scores.
//
// Every emitted token is reported with the encoder frame it was emitted at and
// its predicted duration, so the caller can time the words (wordsFromTokens).
func decodeTDT(encFrames [][]float32, blank int, durations []int, initialState any, predict predictFn, join joinFn) ([]decodedToken, error) {
	if len(durations) == 0 {
		return nil, fmt.Errorf("parakeet: model declares no durations")
	}

	// The prediction network is primed with the blank token as
	// start-of-sequence, which is how NeMo initialises an RNN-T hypothesis.
	decOut, state, err := predict(blank, initialState)
	if err != nil {
		return nil, fmt.Errorf("parakeet: prime prediction network: %w", err)
	}

	var hyp []decodedToken
	for t := 0; t < len(encFrames); {
		emitted := 0
		for {
			logits, err := join(encFrames[t], decOut)
			if err != nil {
				return nil, fmt.Errorf("parakeet: joiner at frame %d: %w", t, err)
			}
			if len(logits) != blank+1+len(durations) {
				return nil, fmt.Errorf("parakeet: joiner returned %d logits, want %d (%d tokens + %d durations)",
					len(logits), blank+1+len(durations), blank+1, len(durations))
			}

			token := argmax(logits[:blank+1])
			duration := durations[argmax(logits[blank+1:])]

			if token != blank {
				hyp = append(hyp, decodedToken{id: token, frame: t, duration: duration})
				decOut, state, err = predict(token, state)
				if err != nil {
					return nil, fmt.Errorf("parakeet: prediction network after token %d: %w", token, err)
				}
				emitted++
			}

			if duration > 0 {
				t += duration
				break
			}
			// Duration 0 asks for another symbol at this same frame. Honour it
			// only while the model is actually producing symbols: a blank here,
			// or too long a run, means no progress is being made.
			if token == blank || emitted >= maxSymbolsPerFrame {
				t++
				break
			}
		}
	}
	return hyp, nil
}

// argmax returns the index of the largest value. An empty slice returns 0,
// which cannot arise for a well-formed joiner output — the caller checks the
// logit count before this is reached.
func argmax(xs []float32) int {
	best := 0
	for i := 1; i < len(xs); i++ {
		if xs[i] > xs[best] {
			best = i
		}
	}
	return best
}
