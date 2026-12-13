//go:build cgo

package parakeet

import (
	"encoding/binary"
	"os"
	"strings"
	"testing"
	"time"
)

// The offline tests in this package prove the pieces: the FFT against the DFT
// definition, the mel scale against librosa's breakpoint, the decode loop
// against a scripted network. None of them can prove the ONE thing that
// actually matters — that the features this code produces are the features
// Parakeet was trained on. A preprocessing mismatch does not raise an error;
// the encoder consumes whatever it is handed and the transducer emits
// confident nonsense.
//
// So this is the acceptance gate. It needs the real model and a real recording,
// and it is skipped without them:
//
//	CHAT_VOICE_MODEL_DIR=/usr/lib/omni-chat/models \
//	CHAT_VOICE_TEST_WAV=testdata/hello.wav \
//	CHAT_VOICE_TEST_TRANSCRIPT="file a bug about the tree widget" \
//	  go test ./internal/parakeet -run TestLive -v
//
// CHAT_VOICE_TEST_WAV must already be the transport format (16 kHz mono PCM16) —
// the same contract every caller meets.

func liveModel(t *testing.T) *Model {
	t.Helper()
	dir := os.Getenv("CHAT_VOICE_MODEL_DIR")
	if dir == "" {
		t.Skip("CHAT_VOICE_MODEL_DIR not set; skipping the live model test")
	}
	m, err := New(dir, os.Getenv("ORT_LIB_PATH"))
	if err != nil {
		t.Fatalf("load model from %s: %v", dir, err)
	}
	t.Cleanup(m.Close)
	return m
}

// readTestWAV loads the recording named by CHAT_VOICE_TEST_WAV, insisting on the
// transport format so a failure reads as "your fixture is wrong" rather than
// as a model failure.
//
// The samples the model bundle ships under test_wavs/ are deliberately NOT
// used as a fallback: they are 24 kHz, and converting them here would mean a
// second resampler living in the plugin — the one thing this design says
// belongs to the client. Point CHAT_VOICE_TEST_WAV at an already-converted recording:
//
//	ffmpeg -i test_wavs/en.wav -ar 16000 -ac 1 -c:a pcm_s16le /tmp/en16k.wav
func readTestWAV(t *testing.T) []float32 {
	t.Helper()
	path := os.Getenv("CHAT_VOICE_TEST_WAV")
	if path == "" {
		t.Skip("CHAT_VOICE_TEST_WAV not set; skipping the live transcription test " +
			"(convert one first: ffmpeg -i <in>.wav -ar 16000 -ac 1 -c:a pcm_s16le <out>.wav)")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if len(raw) < 44 {
		t.Fatalf("%s is too short to be a WAV file", path)
	}
	if rate := binary.LittleEndian.Uint32(raw[24:28]); rate != SampleRate {
		t.Fatalf("%s is %d Hz; the fixture must already be %d Hz mono PCM16", path, rate, SampleRate)
	}
	if ch := binary.LittleEndian.Uint16(raw[22:24]); ch != 1 {
		t.Fatalf("%s is %d-channel; the fixture must be mono", path, ch)
	}
	pcm := raw[44:]
	out := make([]float32, len(pcm)/2)
	for i := range out {
		out[i] = float32(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) / 32768
	}
	return out
}

// TestLive_LoadsModel checks that a model directory wires up: the graphs open,
// the mel count and duration set read back, and the token table matches the
// joiner's width. Most export mismatches fail here, with a message naming the
// tensors involved.
func TestLive_LoadsModel(t *testing.T) {
	m := liveModel(t)
	t.Logf("loaded %s", m.Describe())

	if m.feats.numMels != 80 && m.feats.numMels != 128 {
		t.Errorf("mel count = %d, want 80 or 128 — an unexpected export", m.feats.numMels)
	}
	if len(m.durations) < 2 {
		t.Errorf("durations = %v, want the TDT stride set", m.durations)
	}
	if len(m.stateShapes) == 0 {
		t.Error("no decoder state inputs found; the prediction network cannot carry recurrence")
	}
}

// TestLive_TranscribesSilence is the cheapest end-to-end check: silence must
// produce no words, and must not error or hang. It catches a pipeline that is
// wired but hallucinating.
func TestLive_TranscribesSilence(t *testing.T) {
	m := liveModel(t)
	res, err := m.Transcribe(make([]float32, SampleRate)) // one second
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	if strings.TrimSpace(res.Text) != "" {
		t.Errorf("silence transcribed as %q, want empty — the model is hallucinating", res.Text)
	}
	if len(res.Words) != 0 {
		t.Errorf("silence gave %d words, want none", len(res.Words))
	}
}

// TestLive_TranscribesSpeech is the real acceptance criterion. It is the only
// test in this package that can tell a correct preprocessor from a plausible
// one.
func TestLive_TranscribesSpeech(t *testing.T) {
	m := liveModel(t)
	samples := readTestWAV(t)

	start := time.Now()
	res, err := m.Transcribe(samples)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Transcribe: %v", err)
	}
	text := res.Text
	// The whole reason for choosing a transducer over Whisper was CPU speed,
	// so the test reports it rather than leaving it as a claim. A real-time
	// factor below 1 means transcription outruns the recording.
	audioSeconds := float64(len(samples)) / SampleRate
	t.Logf("transcript: %q", text)
	t.Logf("%.1fs of audio in %s (real-time factor %.3f)",
		audioSeconds, elapsed.Round(time.Millisecond), elapsed.Seconds()/audioSeconds)

	if strings.TrimSpace(text) == "" {
		t.Fatal("transcribed real speech as empty")
	}
	want := os.Getenv("CHAT_VOICE_TEST_TRANSCRIPT")
	if want == "" {
		t.Skip("CHAT_VOICE_TEST_TRANSCRIPT not set; transcript logged but not checked")
	}
	if !strings.EqualFold(strings.TrimSpace(text), strings.TrimSpace(want)) {
		t.Errorf("transcript = %q, want %q", text, want)
	}
}
