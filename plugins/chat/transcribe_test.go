package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"strings"
	"testing"

	"example.com/omni-plugin-chat/internal/audio"
	"example.com/omni-plugin-chat/internal/parakeet"
)

// speechWAV builds a 16 kHz mono PCM16 WAV of silent samples: the transport
// format the handler accepts.
func speechWAV(frames int) []byte {
	pcm := make([]byte, frames*2)
	u16 := func(v uint16) []byte { b := make([]byte, 2); binary.LittleEndian.PutUint16(b, v); return b }
	u32 := func(v uint32) []byte { b := make([]byte, 4); binary.LittleEndian.PutUint32(b, v); return b }
	out := append([]byte("RIFF"), u32(uint32(36+len(pcm)))...)
	out = append(out, "WAVEfmt "...)
	out = append(out, u32(16)...)
	out = append(out, u16(1)...)
	out = append(out, u16(audio.Channels)...)
	out = append(out, u32(audio.SampleRate)...)
	out = append(out, u32(audio.SampleRate*2)...)
	out = append(out, u16(2)...)
	out = append(out, u16(audio.BitsPerSample)...)
	out = append(out, "data"...)
	out = append(out, u32(uint32(len(pcm)))...)
	return append(out, pcm...)
}

func callTranscribe(t *testing.T, req transcribeRequest) (transcribeResponse, error) {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := newTranscriber(parakeet.Fake{Text: "file a bug"}, 1).transcribe(context.Background(), body)
	if err != nil {
		return transcribeResponse{}, err
	}
	var resp transcribeResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	return resp, nil
}

func TestTranscribeInline(t *testing.T) {
	resp, err := callTranscribe(t, transcribeRequest{WAV: base64.StdEncoding.EncodeToString(speechWAV(8000))})
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	if resp.Text != "file a bug" {
		t.Errorf("text = %q, want the fake's", resp.Text)
	}
	if resp.Seconds != 0.5 {
		t.Errorf("seconds = %v, want 0.5", resp.Seconds)
	}
	if resp.Model == "" {
		t.Error("model is empty")
	}
}

func TestTranscribeRequiresWAV(t *testing.T) {
	_, err := callTranscribe(t, transcribeRequest{})
	if err == nil || !strings.Contains(err.Error(), "wav is required") {
		t.Fatalf("err = %v, want wav is required", err)
	}
}

// TestTranscribeReturnsWords pins the reply's words array: the fake's words
// arrive under "words", and every item carries exactly the keys text,
// start_ms and end_ms.
func TestTranscribeReturnsWords(t *testing.T) {
	fake := parakeet.Fake{
		Text: "put the box down",
		Words: []parakeet.Word{
			{Text: "put", StartMS: 120, EndMS: 310},
			{Text: "the", StartMS: 320, EndMS: 400},
			{Text: "box", StartMS: 410, EndMS: 600},
			{Text: "down", StartMS: 610, EndMS: 900},
		},
	}
	body, err := json.Marshal(transcribeRequest{WAV: base64.StdEncoding.EncodeToString(speechWAV(8000))})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := newTranscriber(fake, 1).transcribe(context.Background(), body)
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	var resp struct {
		Text    string            `json:"text"`
		Seconds float64           `json:"seconds"`
		Model   string            `json:"model"`
		Words   []json.RawMessage `json:"words"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if resp.Text != fake.Text {
		t.Errorf("text = %q, want %q", resp.Text, fake.Text)
	}
	if len(resp.Words) != len(fake.Words) {
		t.Fatalf("words = %s, want %d words", resp.Words, len(fake.Words))
	}
	for i, wraw := range resp.Words {
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(wraw, &keys); err != nil {
			t.Fatalf("word %d is not an object: %v", i, err)
		}
		if len(keys) != 3 {
			t.Errorf("word %d has %d keys (%s), want exactly text, start_ms, end_ms", i, len(keys), wraw)
		}
		for _, key := range []string{"text", "start_ms", "end_ms"} {
			if _, ok := keys[key]; !ok {
				t.Errorf("word %d has no %q: %s", i, key, wraw)
			}
		}
		var w struct {
			Text    string `json:"text"`
			StartMS int    `json:"start_ms"`
			EndMS   int    `json:"end_ms"`
		}
		if err := json.Unmarshal(wraw, &w); err != nil {
			t.Fatal(err)
		}
		if w.Text != fake.Words[i].Text || w.StartMS != fake.Words[i].StartMS || w.EndMS != fake.Words[i].EndMS {
			t.Errorf("word %d = %+v, want %+v", i, w, fake.Words[i])
		}
	}
}

// TestTranscribeWordsNeverNull pins that a transcription with no words still
// carries the array: the reply says "words":[], never "words":null.
func TestTranscribeWordsNeverNull(t *testing.T) {
	body, err := json.Marshal(transcribeRequest{WAV: base64.StdEncoding.EncodeToString(speechWAV(1600))})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := newTranscriber(parakeet.Fake{Text: "file a bug"}, 1).transcribe(context.Background(), body)
	if err != nil {
		t.Fatalf("transcribe: %v", err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if string(got["words"]) != "[]" {
		t.Errorf("words = %s, want [] — the key is present and never null", got["words"])
	}
}

func TestTranscribeRefusesFileID(t *testing.T) {
	for _, req := range []transcribeRequest{
		{FileID: "file-1"},
		{FileID: "file-1", WAV: base64.StdEncoding.EncodeToString(speechWAV(1600))},
	} {
		_, err := callTranscribe(t, req)
		if err == nil || !strings.Contains(err.Error(), "inline audio only") {
			t.Errorf("req %+v: err = %v, want inline audio only", req.FileID, err)
		}
	}
}

func TestTranscribeInlineCap(t *testing.T) {
	huge := base64.StdEncoding.EncodeToString(make([]byte, maxInlineWAV+1))
	_, err := callTranscribe(t, transcribeRequest{WAV: huge})
	if err == nil {
		t.Fatal("transcribe accepted inline audio above the cap")
	}
	if err != errInlineTooLarge {
		t.Errorf("err = %v, want the inline cap error", err)
	}
}

func TestModelsReportsVoice(t *testing.T) {
	decode := func(t *testing.T, srv *server) (bool, string) {
		t.Helper()
		raw, err := srv.models(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		var voice bool
		var msg string
		if err := json.Unmarshal(got["voice"], &voice); err != nil {
			t.Fatalf("voice = %s: %v", got["voice"], err)
		}
		if err := json.Unmarshal(got["voice_message"], &msg); err != nil {
			t.Fatalf("voice_message = %s: %v", got["voice_message"], err)
		}
		return voice, msg
	}
	cfg, reason := loadChatConfigFrom(map[string]string{}, map[string]string{})
	if reason != "" {
		t.Fatal(reason)
	}

	with := &server{cfg: cfg, voice: newVoiceController(cfg, "")}
	vc := with.voice
	vc.setLoaded(newTranscriber(parakeet.Fake{Text: "x"}, 1), nil)
	if voice, msg := decode(t, with); !voice || msg != "" {
		t.Errorf("with a transcriber: voice=%v voice_message=%q, want true and empty", voice, msg)
	}

	without := &server{cfg: cfg, voice: newVoiceController(cfg, "")}
	if voice, msg := decode(t, without); voice || msg == "" {
		t.Errorf("without a transcriber: voice=%v voice_message=%q, want false and a reason", voice, msg)
	}
	if voice, msg := decode(t, &server{cfg: cfg}); voice || msg == "" {
		t.Errorf("without a transcriber or controller: voice=%v voice_message=%q, want false and a reason", voice, msg)
	}
}

func TestVoiceConfigIsOptional(t *testing.T) {
	for _, values := range []map[string]string{
		{"CHAT_VOICE_MODEL_DIR": ""},
		{"CHAT_VOICE_MODEL_DIR": "  "},
		{},
	} {
		cfg, reason := loadChatConfigFrom(values, map[string]string{})
		if reason != "" {
			t.Errorf("values %v: reason = %q", values, reason)
		}
		if cfg.VoiceModelDir != "" {
			t.Errorf("values %v: VoiceModelDir = %q", values, cfg.VoiceModelDir)
		}
		vc := newVoiceController(cfg, "")
		vc.start(context.Background())
		if vc.IsLoaded() {
			t.Errorf("values %v: voice loaded without a model directory or download", values)
		}
		msg := vc.Reason()
		if !strings.Contains(msg, "CHAT_VOICE_DOWNLOAD") {
			t.Errorf("values %v: reason %q does not name CHAT_VOICE_DOWNLOAD", values, msg)
		}
	}
	// A directory that does not exist is no fault either: with the
	// download off the voice is off with a reason.
	cfg, reason := loadChatConfigFrom(map[string]string{"CHAT_VOICE_MODEL_DIR": "/nonexistent/models"}, map[string]string{})
	if reason != "" {
		t.Errorf("missing dir: reason = %q", reason)
	}
	vc := newVoiceController(cfg, "")
	vc.start(context.Background())
	if vc.IsLoaded() {
		t.Error("missing dir: voice loaded")
	}
	if msg := vc.Reason(); !strings.Contains(msg, "CHAT_VOICE_DOWNLOAD") {
		t.Errorf("missing dir: reason %q does not name CHAT_VOICE_DOWNLOAD", msg)
	}
}
