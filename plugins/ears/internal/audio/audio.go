// Package audio decodes the one audio format this plugin accepts: 16 kHz mono
// signed 16-bit PCM in a RIFF/WAVE container.
//
// The narrowness is the point. Parakeet is trained at 16 kHz mono, so audio
// has to arrive that way, and the conversion belongs on the client that
// captured it — resampling here would mean shipping 3x the bytes to do work
// the recorder could have done for free. Accepting other RATES "helpfully"
// would also hide the failure that matters: an ASR model does not reject
// mis-declared audio, it transcribes it as noise, so a WAV whose header lies
// about its rate produces a confident wrong transcript with nothing to trace
// it back to. Rejecting at the door turns that into an error naming the cause.
//
// Strict about the FORMAT is not the same as strict about the CONTAINER,
// though, and the two were confused here once: the chunk walk below replaced
// fixed 44-byte offsets after a real recording arrived with an 18-byte `fmt `
// chunk (the optional cbSize field) and was rejected for "no data chunk". That
// file was perfectly good 16 kHz mono PCM. A container variant the RIFF spec
// allows is not a format error, and refusing it buys nothing.
//
// **invariant:** Decode returns samples only for audio that is 16 kHz mono
// PCM16; anything else is an error identifying which field differs.
package audio

import (
	"encoding/binary"
	"fmt"
)

// The transport format, matching garnish's app/voice constants of the same
// name. The two are separate modules and each states the contract it enforces;
// the pair being written down twice is what lets either side name a mismatch.
const (
	SampleRate    = 16000
	Channels      = 1
	BitsPerSample = 16
)

// riffHeaderSize is the fixed prelude before the first chunk: "RIFF", the
// file size, and "WAVE".
const riffHeaderSize = 12

// chunkHeaderSize is a chunk's 4-byte id plus its 4-byte little-endian size.
const chunkHeaderSize = 8

// minFmtChunk is the PCM `fmt ` chunk's required extent. Encoders commonly
// write 18 (adding a cbSize of 0) or 40 (WAVE_FORMAT_EXTENSIBLE); the first 16
// bytes mean the same thing in every case, which is why this is a floor rather
// than an equality.
const minFmtChunk = 16

// Decode validates wav against the transport format and returns its samples as
// mono floats in [-1, 1).
func Decode(wav []byte) ([]float32, error) {
	pcm, err := validate(wav)
	if err != nil {
		return nil, err
	}
	out := make([]float32, len(pcm)/2)
	for i := range out {
		out[i] = float32(int16(binary.LittleEndian.Uint16(pcm[i*2:]))) / 32768
	}
	return out, nil
}

// Validate reports whether wav is the transport format, naming the first field
// that differs.
func Validate(wav []byte) error {
	_, err := validate(wav)
	return err
}

// validate checks the format and returns the PCM payload.
func validate(wav []byte) ([]byte, error) {
	if len(wav) < riffHeaderSize {
		return nil, fmt.Errorf("audio is %d bytes, too short to be a WAV file", len(wav))
	}
	if string(wav[0:4]) != "RIFF" || string(wav[8:12]) != "WAVE" {
		return nil, fmt.Errorf("audio is not a RIFF/WAVE file")
	}

	fmtChunk, _, ok := findChunk(wav, "fmt ")
	if !ok {
		return nil, fmt.Errorf("WAV has no %q chunk", "fmt ")
	}
	if len(fmtChunk) < minFmtChunk {
		return nil, fmt.Errorf("WAV %q chunk is %d bytes, want at least %d", "fmt ", len(fmtChunk), minFmtChunk)
	}
	if format := binary.LittleEndian.Uint16(fmtChunk[0:2]); format != 1 {
		return nil, fmt.Errorf("WAV audio format is %d, want 1 (integer PCM)", format)
	}
	if channels := int(binary.LittleEndian.Uint16(fmtChunk[2:4])); channels != Channels {
		return nil, fmt.Errorf("WAV is %d-channel, want mono — the client must downmix before uploading", channels)
	}
	if rate := int(binary.LittleEndian.Uint32(fmtChunk[4:8])); rate != SampleRate {
		return nil, fmt.Errorf("WAV is %d Hz, want %d Hz — the client must resample before uploading", rate, SampleRate)
	}
	if bits := int(binary.LittleEndian.Uint16(fmtChunk[14:16])); bits != BitsPerSample {
		return nil, fmt.Errorf("WAV is %d-bit, want %d-bit", bits, BitsPerSample)
	}

	data, declared, ok := findChunk(wav, "data")
	if !ok {
		return nil, fmt.Errorf("WAV has no %q chunk", "data")
	}
	// A data chunk shorter than its header promises means the upload was cut
	// off. Transcribing what arrived would silently drop the end of what
	// somebody said, so this reports instead — the caller can retry a fetch,
	// and cannot retry a transcript it was never told was partial.
	if declared > len(data) {
		return nil, fmt.Errorf("WAV data chunk declares %d bytes but the file carries %d — the recording is incomplete",
			declared, len(data))
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("recording is empty (no audio captured)")
	}
	if len(data)%2 != 0 {
		return nil, fmt.Errorf("WAV data chunk holds %d bytes, not a whole number of 16-bit samples", len(data))
	}
	return data, nil
}

// findChunk walks the RIFF chunk list and returns the named chunk's payload
// along with the size its header declared — which the caller compares against
// the payload actually present to detect a truncated file.
//
// Walking rather than indexing fixed offsets is what the format actually
// specifies: a `fmt ` chunk may be 16, 18, or 40 bytes, and encoders are free
// to put LIST/INFO or fact chunks before the audio. A declared size that runs
// past the end of the buffer is clamped here so the walk can never slice out
// of bounds; reporting that clamp is the caller's job.
func findChunk(wav []byte, id string) (payload []byte, declared int, ok bool) {
	for pos := riffHeaderSize; pos+chunkHeaderSize <= len(wav); {
		chunkID := string(wav[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(wav[pos+4 : pos+8]))
		start := pos + chunkHeaderSize
		end := start + size
		if end > len(wav) || end < start { // truncated, or a size that overflows int
			end = len(wav)
		}
		if chunkID == id {
			return wav[start:end], size, true
		}
		// Chunks are word-aligned: an odd size carries one padding byte.
		pos = end
		if size%2 != 0 {
			pos++
		}
	}
	return nil, 0, false
}

// Seconds reports the duration of a validated recording — for logging and for
// bounding how long an inference is allowed to take.
func Seconds(samples []float32) float64 {
	return float64(len(samples)) / SampleRate
}
