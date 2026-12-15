package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"example.com/omni-plugin-chat/internal/parakeet"
	"example.com/omni-plugin-chat/internal/voicemodel"
	"example.com/omni/plugin"
)

// voiceState is the controller's state: the model is not loaded, a
// download is under way, the model loaded, or loading of a supplied
// model failed.
type voiceState int

const (
	voiceOff voiceState = iota
	voiceDownloading
	voiceLoaded
	voiceFailed
)

// voiceController decides where the speech model comes from, loads it,
// and, in download mode, downloads it in the background with retries.
// The model, when loaded, is shared with the transcribe handler and
// chat.models through the mutex; state changes are published the same
// way.
type voiceController struct {
	cfg      Config
	stateDir string

	mu     sync.Mutex
	state  voiceState
	model  *transcriber
	closer func()

	lastErr   string
	progDone  int64
	progTotal int64

	// download overrides the model download (tests only).
	download func(ctx context.Context, dir string, opts ...voicemodel.Option) error
	// load overrides loading a model directory (tests only).
	load func(dir string) (*transcriber, func(), error)
	// waitSleep is the sleep between download attempts; tests
	// override it to shorten the delay.
	waitSleep func(ctx context.Context, d time.Duration)
}

// newVoiceController builds a controller for cfg with stateDir as the
// systemd state directory (the --state-dir flag or platform).
func newVoiceController(cfg Config, stateDir string) *voiceController {
	v := &voiceController{cfg: cfg, stateDir: stateDir, progTotal: totalModelBytes()}
	v.download = func(ctx context.Context, dir string, opts ...voicemodel.Option) error {
		return voicemodel.Download(ctx, dir, opts...)
	}
	v.load = v.defaultLoad
	v.waitSleep = func(ctx context.Context, d time.Duration) {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
	return v
}

// totalModelBytes is the pinned manifest's total size: the download
// progress total.
func totalModelBytes() int64 {
	var total int64
	for _, f := range voicemodel.PinnedManifest.Files {
		total += f.Size
	}
	return total
}

// defaultLoad loads a model directory into a transcriber.
func (v *voiceController) defaultLoad(dir string) (*transcriber, func(), error) {
	model, err := parakeet.New(dir, v.cfg.ORTLibPath)
	if err != nil {
		return nil, nil, err
	}
	return newTranscriber(model, v.cfg.VoiceConcurrency), model.Close, nil
}

// resolve decides where the model comes from, in order: a model
// directory that holds a model, then the download setting, then off.
func (v *voiceController) resolve(cfg Config) (mode string, dir string) {
	if cfg.VoiceModelDir != "" {
		if st, err := os.Stat(cfg.VoiceModelDir); err == nil && st.IsDir() {
			return "supplied", cfg.VoiceModelDir
		}
	}
	if cfg.VoiceDownload {
		return "download", filepath.Join(v.stateDir, "models", voicemodel.Version)
	}
	return "off", ""
}

// start decides the model at start. A supplied model loads now, with no
// download whatever CHAT_VOICE_DOWNLOAD says. In download mode the
// target is used when complete; otherwise the download runs in the
// background.
func (v *voiceController) start(ctx context.Context) {
	mode, dir := v.resolve(v.cfg)
	switch mode {
	case "off":
		v.setState(voiceOff)
	case "supplied":
		v.loadDir(dir)
	case "download":
		if voicemodel.Complete(dir) {
			v.loadDir(dir)
			return
		}
		v.setState(voiceDownloading)
		go v.downloadLoop(ctx)
	}
}

// downloadLoop downloads the model in the download mode's target
// directory, retrying with a growing delay for as long as the plugin
// runs; each failed attempt is logged once.
func (v *voiceController) downloadLoop(ctx context.Context) {
	var attempt int
	for {
		mode, dir := v.resolve(v.cfg)
		switch mode {
		case "off":
			return
		case "supplied":
			v.loadDir(dir)
			return
		case "download":
			if voicemodel.Complete(dir) {
				v.loadDir(dir)
				return
			}
			if err := v.downloadModel(ctx, dir); err != nil {
				v.setLastErr(err)
				log.Printf("chat plugin: voice model download failed: %v; retrying", err)
				v.wait(ctx, backoffDelay(attempt))
				attempt++
				continue
			}
			v.loadDir(dir)
			return
		}
	}
}

// backoffDelay is the retry delay: from about a minute up to about an
// hour, growing each attempt.
func backoffDelay(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	// Minute << 6 is already past the hour; capping the shift first keeps
	// the duration from overflowing on a long run of failures.
	if attempt >= 6 {
		return time.Hour
	}
	d := time.Minute << attempt
	if d > time.Hour {
		d = time.Hour
	}
	return d
}

func (v *voiceController) wait(ctx context.Context, d time.Duration) {
	v.waitSleep(ctx, d)
}

// downloadModel downloads the model into dir, reporting progress to
// the controller.
func (v *voiceController) downloadModel(ctx context.Context, dir string) error {
	return v.download(ctx, dir, voicemodel.WithProgress(func(done, total int64) {
		v.mu.Lock()
		v.progDone = done
		if total > 0 {
			v.progTotal = total
		}
		v.mu.Unlock()
	}))
}

// loadDir loads the model in dir, publishing the loaded transcriber.
func (v *voiceController) loadDir(dir string) {
	t, closer, err := v.load(dir)
	if err != nil {
		v.setLastErr(err)
		v.setState(voiceFailed)
		return
	}
	v.setLoaded(t, closer)
}

// setLoaded records a loaded model, publishing the state change.
func (v *voiceController) setLoaded(t *transcriber, closer func()) {
	v.mu.Lock()
	v.model = t
	v.closer = closer
	v.state = voiceLoaded
	v.mu.Unlock()
}

func (v *voiceController) setState(s voiceState) {
	v.mu.Lock()
	v.state = s
	v.mu.Unlock()
}

func (v *voiceController) setLastErr(err error) {
	v.mu.Lock()
	v.lastErr = err.Error()
	v.mu.Unlock()
}

// IsLoaded reports whether the model is loaded.
func (v *voiceController) IsLoaded() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.state == voiceLoaded
}

// Reason is chat.models' voice_message: empty when voice works,
// otherwise why it does not.
func (v *voiceController) Reason() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	switch v.state {
	case voiceLoaded:
		return ""
	case voiceOff:
		return "voice is off: set CHAT_VOICE_DOWNLOAD = true to let the plugin download the model"
	case voiceDownloading:
		if v.lastErr != "" {
			return fmt.Sprintf("voice model download failed: %s; will be retried", v.lastErr)
		}
		total := v.progTotal
		pct := 0
		if total > 0 {
			pct = int(v.progDone * 100 / total)
		}
		return fmt.Sprintf("voice model is downloading: %d%% (%d of %d bytes)", pct, v.progDone, total)
	case voiceFailed:
		if v.lastErr != "" {
			return fmt.Sprintf("%s; will be retried", v.lastErr)
		}
		return "voice model failed to load"
	}
	return ""
}

// ModelDescribe returns the loaded model's description, or "".
func (v *voiceController) ModelDescribe() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.model == nil {
		return ""
	}
	return v.model.model.Describe()
}

// TranscribePending reports whether the transcribe handler is
// registered: the model is loaded at start or a download is under way.
func (v *voiceController) TranscribePending() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.state == voiceLoaded || v.state == voiceDownloading
}

// TranscribeHandler serves transcribe once the model is loaded; until
// then it refuses with a typed refusal.
func (v *voiceController) TranscribeHandler(ctx context.Context, body []byte) ([]byte, error) {
	v.mu.Lock()
	model := v.model
	v.mu.Unlock()
	if model == nil {
		return nil, plugin.Refusef(plugin.CodeNotAllowed, "transcribe: the voice model is still downloading")
	}
	return model.transcribe(ctx, body)
}

// Close closes the model when loaded.
func (v *voiceController) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closer != nil {
		v.closer()
		v.closer = nil
	}
}
