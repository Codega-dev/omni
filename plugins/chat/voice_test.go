package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"example.com/omni-plugin-chat/internal/parakeet"
	"example.com/omni-plugin-chat/internal/voicemodel"
)

func testSHA(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func testManifest(files map[string][]byte) voicemodel.Manifest {
	var names []string
	for n := range files {
		names = append(names, n)
	}
	m := voicemodel.Manifest{Version: "test", Files: []voicemodel.File{}}
	for _, n := range names {
		data := files[n]
		m.Files = append(m.Files, voicemodel.File{Name: n, Size: int64(len(data)), SHA256: testSHA(data)})
	}
	return m
}

func TestVoiceSource(t *testing.T) {
	stateDir := t.TempDir()
	dir := t.TempDir()
	cases := []struct {
		name     string
		values   map[string]string
		wantMode string
		wantDir  string
	}{
		{"supplied", map[string]string{"CHAT_VOICE_MODEL_DIR": dir}, "supplied", dir},
		{"supplied with download on", map[string]string{"CHAT_VOICE_MODEL_DIR": dir, "CHAT_VOICE_DOWNLOAD": "true"}, "supplied", dir},
		{"missing dir with download on", map[string]string{"CHAT_VOICE_MODEL_DIR": "/nonexistent/x", "CHAT_VOICE_DOWNLOAD": "true"}, "download", filepath.Join(stateDir, "models", voicemodel.Version)},
		{"missing dir with download off", map[string]string{"CHAT_VOICE_MODEL_DIR": "/nonexistent/x"}, "off", ""},
		{"nothing", map[string]string{}, "off", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, reason := loadChatConfigFrom(tc.values, map[string]string{})
			if reason != "" {
				t.Fatal(reason)
			}
			vc := newVoiceController(cfg, stateDir)
			mode, gotDir := vc.resolve(cfg)
			if mode != tc.wantMode || gotDir != tc.wantDir {
				t.Errorf("resolve = %q, %q; want %q, %q", mode, gotDir, tc.wantMode, tc.wantDir)
			}
		})
	}
	// With a missing model directory and the download on, the model is
	// downloaded (an attempt is made); with a supplied model directory
	// and the download on, no download is made.
	t.Run("missing dir with download on downloads", func(t *testing.T) {
		cfg, reason := loadChatConfigFrom(map[string]string{"CHAT_VOICE_MODEL_DIR": "/nonexistent/x", "CHAT_VOICE_DOWNLOAD": "true"}, map[string]string{})
		if reason != "" {
			t.Fatal(reason)
		}
		vc := newVoiceController(cfg, stateDir)
		var called atomic.Bool
		vc.download = func(ctx context.Context, dir string, opts ...voicemodel.Option) error {
			called.Store(true)
			return nil
		}
		vc.start(context.Background())
		deadline := time.Now().Add(2 * time.Second)
		for !called.Load() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !called.Load() {
			t.Error("no download attempt for a missing model directory with the download on")
		}
	})
	t.Run("supplied with download on makes no request", func(t *testing.T) {
		cfg, reason := loadChatConfigFrom(map[string]string{"CHAT_VOICE_MODEL_DIR": dir, "CHAT_VOICE_DOWNLOAD": "true"}, map[string]string{})
		if reason != "" {
			t.Fatal(reason)
		}
		vc := newVoiceController(cfg, stateDir)
		vc.download = func(ctx context.Context, dir string, opts ...voicemodel.Option) error {
			t.Error("download must not be called for a supplied model")
			return nil
		}
		vc.load = func(dir string) (*transcriber, func(), error) {
			return newTranscriber(parakeet.Fake{}, 1), func() {}, nil
		}
		vc.start(context.Background())
		if !vc.IsLoaded() {
			t.Error("supplied model should load")
		}
	})
}

func TestVoiceBecomesReady(t *testing.T) {
	files := map[string][]byte{"m.bin": []byte("hello")}
	m := testManifest(files)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[filepath.Base(r.URL.Path)]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(data)
	}))
	defer srv.Close()
	m.BaseURL = srv.URL
	cfg, reason := loadChatConfigFrom(map[string]string{"CHAT_VOICE_DOWNLOAD": "true"}, map[string]string{})
	if reason != "" {
		t.Fatal(reason)
	}
	vc := newVoiceController(cfg, t.TempDir())
	vc.download = func(ctx context.Context, dir string, opts ...voicemodel.Option) error {
		opts = append(opts, voicemodel.WithTestServer())
		return voicemodel.DownloadWith(ctx, dir, m, opts...)
	}
	vc.load = func(dir string) (*transcriber, func(), error) {
		return newTranscriber(parakeet.Fake{Text: "hi"}, 1), func() {}, nil
	}
	ctx := context.Background()
	vc.start(ctx)
	if vc.IsLoaded() {
		t.Fatal("model loaded before the download finished")
	}
	if !vc.TranscribePending() {
		t.Fatal("transcribe should be pending while the download runs")
	}
	_, err := vc.TranscribeHandler(ctx, nil)
	if err == nil || !strings.Contains(err.Error(), "still downloading") {
		t.Fatalf("transcribe during download = %v, want the still-downloading refusal", err)
	}
	s := &server{cfg: cfg, voice: vc}
	raw, err := s.models(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"voice":false`) {
		t.Errorf("models while downloading: %s", raw)
	}
	if !strings.Contains(string(raw), "%") {
		t.Errorf("models while downloading has no percentage: %s", raw)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !vc.IsLoaded() {
		if time.Now().After(deadline) {
			t.Fatal("model never loaded")
		}
		time.Sleep(5 * time.Millisecond)
	}
	raw, err = s.models(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"voice":true`) || !strings.Contains(string(raw), `"voice_message":""`) {
		t.Errorf("models after load: %s", raw)
	}
	_, err = vc.TranscribeHandler(ctx, nil)
	if err == nil || strings.Contains(err.Error(), "still downloading") {
		t.Errorf("transcribe after load = %v, want the model to answer", err)
	}
}

func TestVoiceDownloadFailureKeepsChat(t *testing.T) {
	cfg, reason := loadChatConfigFrom(map[string]string{"CHAT_VOICE_DOWNLOAD": "true"}, map[string]string{})
	if reason != "" {
		t.Fatal(reason)
	}
	vc := newVoiceController(cfg, t.TempDir())
	var attempts atomic.Int64
	vc.download = func(ctx context.Context, dir string, opts ...voicemodel.Option) error {
		attempts.Add(1)
		return fmt.Errorf("boom")
	}
	vc.load = func(dir string) (*transcriber, func(), error) {
		return newTranscriber(parakeet.Fake{}, 1), func() {}, nil
	}
	vc.waitSleep = func(ctx context.Context, d time.Duration) {}
	ctx := context.Background()
	vc.start(ctx)
	deadline := time.Now().Add(2 * time.Second)
	for attempts.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if attempts.Load() < 2 {
		t.Fatalf("only %d download attempts, want at least 2", attempts.Load())
	}
	s := &server{cfg: cfg, voice: vc}
	raw, err := s.models(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	msg := string(raw)
	if !strings.Contains(msg, `"voice":false`) {
		t.Errorf("models with failing download: %s", msg)
	}
	if !strings.Contains(msg, "boom") || !strings.Contains(msg, "will be retried") {
		t.Errorf("voice_message does not carry the error: %s", msg)
	}
}

func TestBackoffDelayCapped(t *testing.T) {
	if d := backoffDelay(0); d != time.Minute {
		t.Fatalf("attempt 0: %v", d)
	}
	prev := time.Duration(0)
	for a := 0; a < 200; a++ {
		d := backoffDelay(a)
		if d < prev || d > time.Hour || d <= 0 {
			t.Fatalf("attempt %d: %v (prev %v)", a, d, prev)
		}
		prev = d
	}
	if prev != time.Hour {
		t.Fatalf("cap = %v", prev)
	}
}
