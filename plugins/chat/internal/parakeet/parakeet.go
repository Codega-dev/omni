// Package parakeet runs NVIDIA's Parakeet TDT speech-recognition model on the
// CPU through ONNX Runtime, in-process — the same shape as the search plugin's
// ONNX embedder, and for the same reason: a resident model with no second
// service to keep in step.
//
// # Why a transducer rather than Whisper
//
// Whisper decodes one token at a time, each step waiting on the last. Parakeet
// is a token-and-duration transducer: it reads the audio once and emits text as
// it goes, striding over silence instead of scoring a blank per frame. On a CPU
// that difference is roughly 4x, which is what makes a hotkey command
// transcribe in about a second on a machine whose GPU is fully committed to
// other work.
//
// # What a model directory holds
//
// The files a sherpa-onnx export produces, all four required. Each graph is
// accepted with or without a quantisation suffix (encoder.int8.onnx is what
// the int8 bundle actually ships, and is preferred when both are present):
//
//	encoder[.int8].onnx   audio features        -> encoder frames
//	decoder[.int8].onnx   previous token+state  -> prediction output, next state
//	joiner[.int8].onnx    encoder+prediction    -> token logits ++ duration logits
//	tokens.txt            "<piece> <id>" per line, sentencepiece pieces
//
// Get them by unpacking
// sherpa-onnx-nemo-parakeet-tdt-0.6b-v3-int8.tar.bz2 from
// https://github.com/k2-fsa/sherpa-onnx/releases/tag/asr-models (the
// pre-exported bundle of https://huggingface.co/nvidia/parakeet-tdt-0.6b-v3).
//
// Measured with that bundle on a Ryzen 3900X under WSL2: 7.7 s of speech
// transcribed in 868 ms, a real-time factor of 0.11. Loading the model costs
// about 5 s, once, at plugin startup.
//
// # The preprocessing is the risk
//
// The encoder is fed log-mel features that must match NeMo's training-time
// preprocessor exactly — window, stride, mel scale, normalisation. Getting one
// of those wrong does not raise an error; it produces confident nonsense. See
// features.go, where every constant is pinned to the NeMo config rather than
// chosen, and live_test.go, which is the only test that can actually prove the
// pipeline end to end.
//
// **invariant:** a Model is immutable after New returns and Transcribe is safe
// to call concurrently — ONNX Runtime sessions are, and nothing else is shared.
package parakeet

import (
	"fmt"
	"strings"
)

// SampleRate is the only rate Parakeet accepts. Callers convert before they get
// here; see the audio package for the contract that enforces it.
const SampleRate = 16000

// Word is one spoken word with the milliseconds it occupied, measured from the
// start of the audio: StartMS is when the word began, EndMS when it finished.
type Word struct {
	Text    string
	StartMS int
	EndMS   int
}

// Result is one transcription: the verbatim text plus the words with the
// times they were spoken. The words' texts, in order, are strings.Fields of
// Text; Words is empty when the hypothesis holds no words.
type Result struct {
	Text  string
	Words []Word
}

// Transcriber turns 16 kHz mono samples into text and the times each word was
// spoken. The interface exists so the plugin can be built and tested without
// ONNX Runtime present — see Fake.
type Transcriber interface {
	Transcribe(samples []float32) (Result, error)
	// Describe names the model backing this transcriber, for the startup log
	// and the plugin's registration status.
	Describe() string
}

// Fake is a Transcriber that returns a canned transcript. It exists for tests
// and for a development machine with no model files, NOT as a silent fallback:
// the plugin registers as needs-configuration rather than substituting this for
// a model an operator asked for, because a plugin that quietly transcribes
// every recording to the same string is worse than one that says it cannot.
type Fake struct {
	Text  string
	Words []Word
}

func (f Fake) Transcribe([]float32) (Result, error) { return Result{Text: f.Text, Words: f.Words}, nil }
func (f Fake) Describe() string                     { return "fake (no model)" }

// tokenTable maps token ids to their sentencepiece pieces.
type tokenTable struct {
	pieces []string
	blank  int
}

// parseTokens reads a sherpa-style tokens.txt: one "<piece> <id>" per line,
// ids dense from zero. The blank is the highest id — the transducer convention
// the joiner's logit layout assumes.
func parseTokens(text string) (*tokenTable, error) {
	byID := map[int]string{}
	maxID := -1
	for lineNo, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("tokens.txt line %d: want %q, got %q", lineNo+1, "<piece> <id>", line)
		}
		var id int
		if _, err := fmt.Sscanf(fields[1], "%d", &id); err != nil {
			return nil, fmt.Errorf("tokens.txt line %d: %q is not an id", lineNo+1, fields[1])
		}
		byID[id] = fields[0]
		if id > maxID {
			maxID = id
		}
	}
	if maxID < 1 {
		return nil, fmt.Errorf("tokens.txt holds %d tokens", maxID+1)
	}
	pieces := make([]string, maxID+1)
	for id := 0; id <= maxID; id++ {
		piece, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("tokens.txt has no entry for id %d (ids must be dense from 0)", id)
		}
		pieces[id] = piece
	}
	return &tokenTable{pieces: pieces, blank: maxID}, nil
}

// decode joins sentencepiece pieces into text. "▁" marks a word start; every
// other piece continues the current word.
func (t *tokenTable) decode(ids []int) string {
	var b strings.Builder
	for _, id := range ids {
		if id < 0 || id >= len(t.pieces) {
			continue
		}
		piece := t.pieces[id]
		if rest, ok := strings.CutPrefix(piece, "▁"); ok {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(rest)
			continue
		}
		b.WriteString(piece)
	}
	return strings.TrimSpace(b.String())
}
