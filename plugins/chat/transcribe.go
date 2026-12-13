package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"example.com/omni-plugin-chat/internal/audio"
	"example.com/omni-plugin-chat/internal/parakeet"
)

// transcribeRequest is one call to the `transcribe` handler: a short
// utterance sent inline. FileID is decoded only to refuse it by name: the
// stored-recording path is gone, and a caller still sending an id must hear
// that rather than "wav is required".
type transcribeRequest struct {
	FileID string `json:"file_id,omitempty"`
	WAV    string `json:"wav,omitempty"` // base64 of a 16 kHz mono 16-bit PCM WAV
}

type transcribeResponse struct {
	Text    string     `json:"text"`
	Seconds float64    `json:"seconds"`
	Model   string     `json:"model"`
	Words   []wordJSON `json:"words"`
}

// wordJSON is one spoken word on the wire: the word and the milliseconds it
// occupied, measured from the start of the audio.
type wordJSON struct {
	Text    string `json:"text"`
	StartMS int    `json:"start_ms"`
	EndMS   int    `json:"end_ms"`
}

// maxInlineWAV caps the inline audio. 16 kHz mono PCM16 is 32 kB per second,
// so this is about four minutes — far above any chat utterance, and low
// enough that the handler cannot become a way to push a long recording
// through the server.
const maxInlineWAV = 8 << 20

var errInlineTooLarge = fmt.Errorf(
	"transcribe: inline audio exceeds %d bytes; send a shorter clip", maxInlineWAV)

// transcriber serves `transcribe`: audio in, verbatim text and the times each
// word was spoken out.
type transcriber struct {
	model parakeet.Transcriber
	// slots bounds simultaneous inferences. ONNX Runtime already spreads one
	// inference across cores, so overlapping two does not raise throughput —
	// it doubles everyone's latency.
	slots chan struct{}
}

func newTranscriber(model parakeet.Transcriber, concurrency int) *transcriber {
	if concurrency < 1 {
		concurrency = 1
	}
	return &transcriber{model: model, slots: make(chan struct{}, concurrency)}
}

// loadVoice loads the speech model named by cfg. It never faults the
// plugin: on failure it returns a nil transcriber and the reason, which
// main logs once and chat.models reports as voice_message. The closer is
// non-nil exactly when the transcriber is.
func loadVoice(cfg Config) (*transcriber, func(), string) {
	if cfg.VoiceModelDir == "" {
		return nil, nil, "CHAT_VOICE_MODEL_DIR is not set; download the model from " + parakeet.ModelDownloadURL
	}
	if st, err := os.Stat(cfg.VoiceModelDir); err != nil || !st.IsDir() {
		return nil, nil, fmt.Sprintf("CHAT_VOICE_MODEL_DIR=%s is not a directory; download the model from %s",
			cfg.VoiceModelDir, parakeet.ModelDownloadURL)
	}
	model, err := parakeet.New(cfg.VoiceModelDir, cfg.ORTLibPath)
	if err != nil {
		return nil, nil, fmt.Sprintf("CHAT_VOICE_MODEL_DIR=%s: %v", cfg.VoiceModelDir, err)
	}
	return newTranscriber(model, cfg.VoiceConcurrency), model.Close, ""
}

// transcribe is the reverse-RPC handler. The client owns conversion to the
// transport format: the handler does not resample, and audio.Decode refuses
// anything else by name.
func (t *transcriber) transcribe(ctx context.Context, body []byte) ([]byte, error) {
	var req transcribeRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("transcribe: malformed request: %w", err)
	}
	wav, err := inlineWAV(req)
	if err != nil {
		return nil, err
	}
	samples, err := audio.Decode(wav)
	if err != nil {
		return nil, fmt.Errorf("transcribe: %w", err)
	}
	seconds := audio.Seconds(samples)
	start := time.Now()

	select {
	case t.slots <- struct{}{}:
		defer func() { <-t.slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	res, err := t.model.Transcribe(samples)
	if err != nil {
		return nil, fmt.Errorf("transcribe: %w", err)
	}
	log.Printf("chat plugin: transcribed %.1fs of audio in %s (%d chars)", seconds, time.Since(start).Round(time.Millisecond), len(res.Text))
	// words is always an array, never null: a transcription with no words
	// marshals as [].
	words := make([]wordJSON, 0, len(res.Words))
	for _, w := range res.Words {
		words = append(words, wordJSON{Text: w.Text, StartMS: w.StartMS, EndMS: w.EndMS})
	}
	return json.Marshal(transcribeResponse{Text: res.Text, Seconds: seconds, Model: t.model.Describe(), Words: words})
}

// inlineWAV resolves the request to WAV bytes.
func inlineWAV(req transcribeRequest) ([]byte, error) {
	if req.FileID != "" {
		return nil, fmt.Errorf("transcribe: inline audio only; file_id is not accepted, send the recording as wav")
	}
	if req.WAV == "" {
		return nil, fmt.Errorf("transcribe: wav is required")
	}
	// DecodedLen only bounds the true size — padding makes it overshoot by up
	// to two bytes — so it guards the allocation and the decoded length
	// decides.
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
}
