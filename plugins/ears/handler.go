package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"example.com/omni-plugin-ears/internal/audio"
	"example.com/omni-plugin-ears/internal/parakeet"
)

// transcribeRequest is one call to the `transcribe` handler. Exactly one of
// FileID and WAV must be set.
//
// The two shapes exist because the two callers hold different things. A voice
// task already uploaded its recording as durable evidence on the ticket, so it
// sends an id and the audio never transits the server. A chat utterance was
// never uploaded and has no reason to be — at a few hundred kilobytes, sending
// it inline is cheaper than a store round trip plus the orphaned blob it would
// leave behind.
type transcribeRequest struct {
	FileID string `json:"file_id,omitempty"`
	WAV    string `json:"wav,omitempty"` // base64-encoded WAV, for small clips
}

type transcribeResponse struct {
	Text    string  `json:"text"`
	Seconds float64 `json:"seconds"`
	Model   string  `json:"model"`
}

// maxInlineWAV caps the base64 path. 16 kHz mono PCM16 is 32 kB per second, so
// this is about four minutes — far above any chat utterance, and low enough
// that the inline path cannot become a way to push a long recording through
// the server by accident.
const maxInlineWAV = 8 << 20

// errInlineTooLarge names the other path rather than just refusing: a caller
// over the inline limit has a recording worth storing anyway.
var errInlineTooLarge = fmt.Errorf(
	"transcribe: inline audio exceeds %d bytes; upload it and send file_id instead", maxInlineWAV)

// audioStore fetches a stored recording's bytes by id; *fileFetcher satisfies
// it, tests substitute a fake so no blob store is needed under `go test`.
type audioStore interface {
	Fetch(ctx context.Context, id string) ([]byte, error)
}

type server struct {
	model parakeet.Transcriber
	files audioStore
	// slots serialises inference. ONNX Runtime already parallelises one
	// inference across cores, so overlapping two does not raise throughput —
	// it just doubles everyone's latency and thrashes cache. Scaling out is a
	// second replica of this plugin (the handler registers load-balanced),
	// not more concurrency inside one process.
	slots chan struct{}
}

func newServer(model parakeet.Transcriber, files audioStore, concurrency int) *server {
	if concurrency < 1 {
		concurrency = 1
	}
	return &server{model: model, files: files, slots: make(chan struct{}, concurrency)}
}

// transcribe is the reverse-RPC handler: audio in, verbatim text out. It holds
// no ticket semantics deliberately — what a transcript MEANS is the caller's
// business, which is what keeps this plugin a capability rather than a second
// owner of the Task pipeline.
func (s *server) transcribe(ctx context.Context, body []byte) ([]byte, error) {
	var req transcribeRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("transcribe: malformed request: %w", err)
	}

	wav, err := s.audioFor(ctx, req)
	if err != nil {
		return nil, err
	}
	samples, err := audio.Decode(wav)
	if err != nil {
		// The client owns conversion, so this names what arrived and what was
		// expected rather than resampling on its behalf.
		return nil, fmt.Errorf("transcribe: %w", err)
	}

	seconds := audio.Seconds(samples)
	start := time.Now()

	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	text, err := s.model.Transcribe(samples)
	if err != nil {
		return nil, fmt.Errorf("transcribe: %w", err)
	}
	log.Printf("ears: transcribed %.1fs of audio in %s (%d chars)", seconds, time.Since(start).Round(time.Millisecond), len(text))

	return json.Marshal(transcribeResponse{Text: text, Seconds: seconds, Model: s.model.Describe()})
}

// audioFor resolves the request to WAV bytes, insisting on exactly one source.
// Accepting both and preferring one would make a caller's bug — sending stale
// inline audio alongside a fresh id — look like a working request.
func (s *server) audioFor(ctx context.Context, req transcribeRequest) ([]byte, error) {
	switch {
	case req.FileID != "" && req.WAV != "":
		return nil, fmt.Errorf("transcribe: set file_id or wav, not both")
	case req.FileID != "":
		return s.files.Fetch(ctx, req.FileID)
	case req.WAV != "":
		// DecodedLen only bounds the true size — padding makes it overshoot by
		// up to two bytes — so it guards the allocation and the decoded length
		// is what actually decides.
		if base64.StdEncoding.DecodedLen(len(req.WAV)) > maxInlineWAV+2 {
			return nil, errInlineTooLarge
		}
		wav, err := base64.StdEncoding.DecodeString(req.WAV)
		if err != nil {
			return nil, fmt.Errorf("transcribe: wav is not valid base64: %w", err)
		}
		if len(wav) > maxInlineWAV {
			return nil, errInlineTooLarge
		}
		return wav, nil
	default:
		return nil, fmt.Errorf("transcribe: request has neither file_id nor wav")
	}
}
