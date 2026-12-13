package audio

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"
)

func wav(rate, bits, channels int, pcm []byte) []byte {
	blockAlign := channels * bits / 8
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

// TestDecode_ScalesSamples pins the conversion to floats in [-1, 1): the
// encoder's normalisation assumes that range, and a factor-of-two error here
// would shift every log-mel feature by a constant.
func TestDecode_ScalesSamples(t *testing.T) {
	pcm := make([]byte, 8)
	values := []int16{0, 16384, -16384, 32767}
	for i, v := range values {
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(v))
	}
	got, err := Decode(wav(SampleRate, BitsPerSample, Channels, pcm))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	want := []float32{0, 0.5, -0.5, 32767.0 / 32768}
	if len(got) != len(want) {
		t.Fatalf("got %d samples, want %d", len(got), len(want))
	}
	for i := range want {
		if math.Abs(float64(got[i]-want[i])) > 1e-6 {
			t.Errorf("sample %d = %v, want %v", i, got[i], want[i])
		}
	}
}

// TestValidate_RejectsUnconvertedAudio pins that each violation names itself.
// The message is the whole value of this gate: the client owns conversion, so
// the error has to say which field to fix.
func TestValidate_RejectsUnconvertedAudio(t *testing.T) {
	for _, tc := range []struct {
		name, wantIn string
		wav          []byte
	}{
		{"48 kHz", "48000 Hz", wav(48000, 16, 1, make([]byte, 64))},
		{"44.1 kHz", "44100 Hz", wav(44100, 16, 1, make([]byte, 64))},
		{"stereo", "2-channel", wav(SampleRate, 16, 2, make([]byte, 64))},
		{"32-bit", "32-bit", wav(SampleRate, 32, 1, make([]byte, 64))},
		{"empty", "empty", wav(SampleRate, 16, 1, nil)},
		{"too short to hold a RIFF header", "too short", make([]byte, 8)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.wav)
			if err == nil {
				t.Fatalf("Validate accepted %s", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantIn) {
				t.Errorf("error %q does not contain %q", err, tc.wantIn)
			}
		})
	}
}

func TestValidate_AcceptsTransportFormat(t *testing.T) {
	if err := Validate(wav(SampleRate, BitsPerSample, Channels, make([]byte, 320))); err != nil {
		t.Fatalf("Validate rejected the transport format: %v", err)
	}
}

// TestValidate_RejectsNonRIFF guards against a caller sending some other
// container (mp3, ogg) that happens to be the right size.
func TestValidate_RejectsNonRIFF(t *testing.T) {
	notWAV := make([]byte, 100)
	copy(notWAV, "OggS")
	if err := Validate(notWAV); err == nil {
		t.Fatal("Validate accepted a non-RIFF container")
	}
}

// TestValidate_RejectsMisdeclaredDataSize catches a header promising more
// audio than the file carries, which would otherwise be read as truncated
// speech.
func TestValidate_RejectsMisdeclaredDataSize(t *testing.T) {
	w := wav(SampleRate, BitsPerSample, Channels, make([]byte, 320))
	binary.LittleEndian.PutUint32(w[40:44], 9999)
	if err := Validate(w); err == nil {
		t.Fatal("Validate accepted a mis-declared data chunk size")
	}
}

// wavExtendedFmt writes the same audio with an 18-byte `fmt ` chunk — the
// optional cbSize field that many encoders emit. It is ordinary PCM, and the
// data chunk consequently starts at 46 rather than the canonical 44.
func wavExtendedFmt(rate, bits, channels int, pcm []byte) []byte {
	blockAlign := channels * bits / 8
	out := make([]byte, 0, 46+len(pcm))
	u16 := func(v uint16) []byte { b := make([]byte, 2); binary.LittleEndian.PutUint16(b, v); return b }
	u32 := func(v uint32) []byte { b := make([]byte, 4); binary.LittleEndian.PutUint32(b, v); return b }
	out = append(out, "RIFF"...)
	out = append(out, u32(uint32(38+len(pcm)))...)
	out = append(out, "WAVE"...)
	out = append(out, "fmt "...)
	out = append(out, u32(18)...) // 16 PCM fields + cbSize
	out = append(out, u16(1)...)
	out = append(out, u16(uint16(channels))...)
	out = append(out, u32(uint32(rate))...)
	out = append(out, u32(uint32(rate*blockAlign))...)
	out = append(out, u16(uint16(blockAlign))...)
	out = append(out, u16(uint16(bits))...)
	out = append(out, u16(0)...) // cbSize
	out = append(out, "data"...)
	out = append(out, u32(uint32(len(pcm)))...)
	return append(out, pcm...)
}

// TestValidate_AcceptsExtendedFmtChunk is a regression test for a real
// rejection: a genuine 16 kHz mono recording was refused with "no data chunk"
// because the validator indexed offset 36 instead of walking the chunk list,
// and this file's `fmt ` chunk is 18 bytes. A container variant the RIFF spec
// allows is not a format error.
func TestValidate_AcceptsExtendedFmtChunk(t *testing.T) {
	w := wavExtendedFmt(SampleRate, BitsPerSample, Channels, make([]byte, 320))
	if err := Validate(w); err != nil {
		t.Fatalf("Validate rejected an 18-byte fmt chunk: %v", err)
	}
	got, err := Decode(w)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(got) != 160 {
		t.Errorf("decoded %d samples, want 160 — the data chunk was located at the wrong offset", len(got))
	}
}

// TestValidate_SkipsChunksBeforeData pins the walk against encoders that put
// metadata ahead of the audio.
func TestValidate_SkipsChunksBeforeData(t *testing.T) {
	base := wav(SampleRate, BitsPerSample, Channels, make([]byte, 320))
	// Splice a LIST chunk (odd-sized, so it also exercises the pad byte)
	// between "fmt " and "data".
	list := []byte("LIST")
	sz := make([]byte, 4)
	binary.LittleEndian.PutUint32(sz, 5)
	list = append(list, sz...)
	list = append(list, []byte("INFOx")...)
	list = append(list, 0) // word-alignment pad

	spliced := append([]byte{}, base[:36]...)
	spliced = append(spliced, list...)
	spliced = append(spliced, base[36:]...)

	if err := Validate(spliced); err != nil {
		t.Fatalf("Validate rejected a WAV with a LIST chunk before the audio: %v", err)
	}
	got, err := Decode(spliced)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(got) != 160 {
		t.Errorf("decoded %d samples, want 160", len(got))
	}
}

// TestValidate_RejectsTruncatedDataChunk pins that an interrupted upload is
// reported rather than partially transcribed. A transcript missing its ending,
// with nothing saying so, is the failure mode this whole contract exists to
// prevent — and unlike a bad sample rate, it would read as perfectly fluent.
func TestValidate_RejectsTruncatedDataChunk(t *testing.T) {
	w := wav(SampleRate, BitsPerSample, Channels, make([]byte, 320))
	err := Validate(w[:len(w)-100])
	if err == nil {
		t.Fatal("Validate accepted a file shorter than its data chunk declares")
	}
	if !strings.Contains(err.Error(), "incomplete") {
		t.Errorf("error %q does not say the recording is incomplete", err)
	}
}

func TestSeconds(t *testing.T) {
	if got := Seconds(make([]float32, SampleRate*3)); got != 3 {
		t.Errorf("Seconds = %v, want 3", got)
	}
}
