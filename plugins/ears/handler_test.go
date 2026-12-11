package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"example.com/omni-plugin-ears/internal/audio"
	"example.com/omni-plugin-ears/internal/parakeet"
)

// wavOf builds a WAV in the given format around silent samples, so a test can
// hand the handler exactly the shape it wants to assert on.
func wavOf(rate, bits, channels, frames int) []byte {
	blockAlign := channels * bits / 8
	pcm := make([]byte, frames*blockAlign)
	out := make([]byte, 0, 44+len(pcm))
	u16 := func(v uint16) []byte { b := make([]byte, 2); binary.LittleEndian.PutUint16(b, v); return b }
	u32 := func(v uint32) []byte { b := make([]byte, 4); binary.LittleEndian.PutUint32(b, v); return b }
	out = append(out, "RIFF"...)
	out = append(out, u32(uint32(36+len(pcm)))...)
	out = append(out, "WAVE"...)
	out = append(out, "fmt "...)
	out = append(out, u32(16)...)
	out = append(out, u16(1)...)
	out = append(out, u16(uint16(channels))...)
	out = append(out, u32(uint32(rate))...)
	out = append(out, u32(uint32(rate*blockAlign))...)
	out = append(out, u16(uint16(blockAlign))...)
	out = append(out, u16(uint16(bits))...)
	out = append(out, "data"...)
	out = append(out, u32(uint32(len(pcm)))...)
	return append(out, pcm...)
}

func goodWAV(frames int) []byte {
	return wavOf(audio.SampleRate, audio.BitsPerSample, audio.Channels, frames)
}

// fakeStore stands in for the blob store, recording what was asked for.
type fakeStore struct {
	data    []byte
	err     error
	fetched []string
}

func (f *fakeStore) Fetch(_ context.Context, id string) ([]byte, error) {
	f.fetched = append(f.fetched, id)
	if f.err != nil {
		return nil, f.err
	}
	return f.data, nil
}

func call(t *testing.T, s *server, req transcribeRequest) (transcribeResponse, error) {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	raw, err := s.transcribe(context.Background(), body)
	if err != nil {
		return transcribeResponse{}, err
	}
	var resp transcribeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	return resp, nil
}

func newTestServer(store audioStore) *server {
	return newServer(parakeet.Fake{Text: "file a bug"}, store, 1)
}

// TestTranscribe_FetchesByFileID is the federated path: the request carries an
// id, and the audio is pulled from the store rather than through the server.
func TestTranscribe_FetchesByFileID(t *testing.T) {
	store := &fakeStore{data: goodWAV(1600)}
	resp, err := call(t, newTestServer(store), transcribeRequest{FileID: "file-42"})
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if resp.Text != "file a bug" {
		t.Errorf("text = %q, want %q", resp.Text, "file a bug")
	}
	if len(store.fetched) != 1 || store.fetched[0] != "file-42" {
		t.Errorf("fetched = %v, want [file-42]", store.fetched)
	}
	// 1600 frames at 16 kHz is a tenth of a second.
	if resp.Seconds < 0.09 || resp.Seconds > 0.11 {
		t.Errorf("seconds = %v, want ~0.1", resp.Seconds)
	}
}

// TestTranscribe_AcceptsInlineWAV is the chat path: audio that was never
// uploaded travels inline.
func TestTranscribe_AcceptsInlineWAV(t *testing.T) {
	store := &fakeStore{err: errors.New("the store must not be touched")}
	resp, err := call(t, newTestServer(store), transcribeRequest{
		WAV: base64.StdEncoding.EncodeToString(goodWAV(1600)),
	})
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if resp.Text != "file a bug" {
		t.Errorf("text = %q", resp.Text)
	}
	if len(store.fetched) != 0 {
		t.Errorf("inline audio still hit the store: %v", store.fetched)
	}
}

// TestTranscribe_RejectsAmbiguousSource pins that both sources set is an error
// rather than a silent preference — a caller sending stale inline audio beside
// a fresh id would otherwise get a plausible transcript of the wrong recording.
func TestTranscribe_RejectsAmbiguousSource(t *testing.T) {
	_, err := call(t, newTestServer(&fakeStore{data: goodWAV(1600)}), transcribeRequest{
		FileID: "file-1",
		WAV:    base64.StdEncoding.EncodeToString(goodWAV(1600)),
	})
	if err == nil {
		t.Fatal("transcribe accepted both file_id and wav")
	}
	if !strings.Contains(err.Error(), "not both") {
		t.Errorf("error %q does not explain the conflict", err)
	}
}

func TestTranscribe_RejectsEmptyRequest(t *testing.T) {
	if _, err := call(t, newTestServer(&fakeStore{}), transcribeRequest{}); err == nil {
		t.Fatal("transcribe accepted a request with no audio source")
	}
}

// TestTranscribe_RejectsUnconvertedAudio is the server half of the format
// contract. The client converts; this end refuses anything else and names the
// field that differs, so a client that skips conversion gets an error instead
// of a transcript of noise.
func TestTranscribe_RejectsUnconvertedAudio(t *testing.T) {
	for _, tc := range []struct {
		name, wantIn string
		wav          []byte
	}{
		{"48 kHz", "48000 Hz", wavOf(48000, 16, 1, 1600)},
		{"stereo", "2-channel", wavOf(audio.SampleRate, 16, 2, 1600)},
		{"32-bit", "32-bit", wavOf(audio.SampleRate, 32, 1, 1600)},
		{"empty", "empty", goodWAV(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := call(t, newTestServer(&fakeStore{data: tc.wav}), transcribeRequest{FileID: "f"})
			if err == nil {
				t.Fatalf("transcribe accepted %s audio", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantIn) {
				t.Errorf("error %q does not name the mismatch (%q)", err, tc.wantIn)
			}
		})
	}
}

func TestTranscribe_RejectsMalformedBase64(t *testing.T) {
	_, err := call(t, newTestServer(&fakeStore{}), transcribeRequest{WAV: "not!base64!"})
	if err == nil {
		t.Fatal("transcribe accepted invalid base64")
	}
}

// TestTranscribe_RejectsOversizedInline keeps the inline path from becoming a
// way to push a long recording through the server.
func TestTranscribe_RejectsOversizedInline(t *testing.T) {
	huge := base64.StdEncoding.EncodeToString(make([]byte, maxInlineWAV+1))
	_, err := call(t, newTestServer(&fakeStore{}), transcribeRequest{WAV: huge})
	if err == nil {
		t.Fatal("transcribe accepted inline audio above the cap")
	}
	if !strings.Contains(err.Error(), "file_id") {
		t.Errorf("error %q does not point the caller at the file_id path", err)
	}
}

func TestTranscribe_SurfacesFetchFailure(t *testing.T) {
	store := &fakeStore{err: errors.New("blob store unreachable")}
	_, err := call(t, newTestServer(store), transcribeRequest{FileID: "file-9"})
	if err == nil {
		t.Fatal("transcribe hid a fetch failure")
	}
	if !strings.Contains(err.Error(), "unreachable") {
		t.Errorf("error %q loses the cause", err)
	}
}

func TestTranscribe_RejectsMalformedJSON(t *testing.T) {
	s := newTestServer(&fakeStore{})
	if _, err := s.transcribe(context.Background(), []byte("{not json")); err == nil {
		t.Fatal("transcribe accepted a malformed body")
	}
}

// TestLoadEarsConfig pins the ini-only rule: non-secret config comes from
// the ini map, the environment is ignored, and dev defaults apply when
// keys are absent.
func TestLoadEarsConfig(t *testing.T) {
	t.Run("defaults without a file", func(t *testing.T) {
		cfg := loadEarsConfigFrom(map[string]string{})
		if cfg.Endpoint != defaultEndpoint {
			t.Fatalf("Endpoint = %q; want dev default %q", cfg.Endpoint, defaultEndpoint)
		}
		if cfg.ModelDir != "" {
			t.Fatalf("ModelDir = %q; want empty (needs-configuration)", cfg.ModelDir)
		}
		if cfg.MaxFileBytes != defaultMaxFileBytes {
			t.Fatalf("MaxFileBytes = %d; want default %d", cfg.MaxFileBytes, defaultMaxFileBytes)
		}
		if cfg.Concurrency != defaultConcurrency {
			t.Fatalf("Concurrency = %d; want default %d", cfg.Concurrency, defaultConcurrency)
		}
	})
	t.Run("config ignores env, reads ini", func(t *testing.T) {
		t.Setenv("EARS_MODEL_DIR", "/env/models")
		t.Setenv("EARS_CONCURRENCY", "99")
		cfg := loadEarsConfigFrom(map[string]string{
			"EARS_MODEL_DIR":   "/ini/models",
			"EARS_CONCURRENCY": "2",
		})
		if cfg.ModelDir != "/ini/models" {
			t.Fatalf("ModelDir = %q; want ini value, not env", cfg.ModelDir)
		}
		if cfg.Concurrency != 2 {
			t.Fatalf("Concurrency = %d; want ini value 2, not env 99", cfg.Concurrency)
		}
	})
}

// TestDeclareValues_MatchIniSchema keeps the three surfaces in sync: the
// ini file, the Config struct (via declareValues), and the served schema.
// A values key with no schema field would fail validation on set; a
// schema field with no values entry would show the schema default instead
// of what the plugin runs with. Either drift fails here, not silently in
// prod.
func TestDeclareValues_MatchIniSchema(t *testing.T) {
	fields, err := configSchema()
	if err != nil {
		t.Fatalf("configSchema: %v", err)
	}
	if len(fields) != 5 {
		t.Fatalf("schema fields = %d, want 5 (the ini owns the list)", len(fields))
	}
	schema := map[string]bool{}
	for _, f := range fields {
		if schema[f.Name] {
			t.Errorf("duplicate schema field %q", f.Name)
		}
		schema[f.Name] = true
	}
	cfg := loadEarsConfigFrom(map[string]string{"EARS_MODEL_DIR": "/ini/models"})
	vals := declareValues(cfg)
	for key := range vals {
		if !schema[key] {
			t.Errorf("values key %q names no schema field (sets would fail validation)", key)
		}
	}
	for name := range schema {
		if _, ok := vals[name]; !ok {
			t.Errorf("schema field %q has no values entry (the form would show the default, not the running value)", name)
		}
	}
}
