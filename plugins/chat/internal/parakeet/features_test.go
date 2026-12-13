package parakeet

import (
	"math"
	"math/rand"
	"testing"
)

// TestFFT_MatchesNaiveDFT pins the fast transform against the definition. The
// radix-2 butterfly and its bit-reversal permutation are the kind of code that
// is either exactly right or subtly wrong, and a subtly wrong spectrum reaches
// the encoder as plausible features.
func TestFFT_MatchesNaiveDFT(t *testing.T) {
	const size = 512
	rng := rand.New(rand.NewSource(1))
	frame := make([]float64, size)
	for i := range frame {
		frame[i] = rng.NormFloat64()
	}

	plan := newFFTPlan(size)
	re, im := make([]float64, size), make([]float64, size)
	got := make([]float64, size/2+1)
	plan.powerSpectrum(frame, re, im, got)

	for k := range got {
		var sr, si float64
		for n, v := range frame {
			angle := -2 * math.Pi * float64(k) * float64(n) / float64(size)
			sr += v * math.Cos(angle)
			si += v * math.Sin(angle)
		}
		want := sr*sr + si*si
		if math.Abs(got[k]-want) > 1e-6*math.Max(1, math.Abs(want)) {
			t.Fatalf("bin %d: power = %g, want %g", k, got[k], want)
		}
	}
}

// TestFFT_LocatesATone is the sanity check the DFT comparison cannot give: a
// pure tone must put its energy in the bin that corresponds to its frequency.
func TestFFT_LocatesATone(t *testing.T) {
	const size = 512
	const bin = 40
	frame := make([]float64, size)
	for i := range frame {
		frame[i] = math.Sin(2 * math.Pi * bin * float64(i) / float64(size))
	}
	plan := newFFTPlan(size)
	re, im := make([]float64, size), make([]float64, size)
	power := make([]float64, size/2+1)
	plan.powerSpectrum(frame, re, im, power)

	peak := 0
	for k, v := range power {
		if v > power[peak] {
			peak = k
		}
	}
	if peak != bin {
		t.Errorf("peak bin = %d, want %d", peak, bin)
	}
}

// TestMelScale_SlaneyBreakpoint pins the mel scale to librosa's Slaney
// definition rather than the HTK formula most references quote. The two agree
// nowhere, and the filterbank Parakeet trained with is librosa's: at the
// 1 kHz breakpoint the linear and logarithmic halves must meet at exactly 15.
func TestMelScale_SlaneyBreakpoint(t *testing.T) {
	if got := hzToMel(1000); math.Abs(got-15) > 1e-9 {
		t.Errorf("hzToMel(1000) = %v, want 15 (the Slaney linear/log breakpoint)", got)
	}
	if got := melToHz(15); math.Abs(got-1000) > 1e-9 {
		t.Errorf("melToHz(15) = %v, want 1000", got)
	}
}

func TestMelScale_RoundTrips(t *testing.T) {
	for _, hz := range []float64{0, 100, 999, 1000, 1001, 4000, 8000} {
		if got := melToHz(hzToMel(hz)); math.Abs(got-hz) > 1e-6 {
			t.Errorf("melToHz(hzToMel(%v)) = %v", hz, got)
		}
	}
}

// TestMelFilterbank_Shape checks the properties a correct triangular bank has,
// which is as far as an offline test can go without a librosa reference.
func TestMelFilterbank_Shape(t *testing.T) {
	const numMels = 128
	bank := melFilterbank(numMels, fftSize, SampleRate)
	if len(bank) != numMels {
		t.Fatalf("got %d filters, want %d", len(bank), numMels)
	}
	for m, filter := range bank {
		if len(filter) != fftSize/2+1 {
			t.Fatalf("filter %d has %d bins, want %d", m, len(filter), fftSize/2+1)
		}
		nonZero := 0
		for _, w := range filter {
			if w < 0 {
				t.Fatalf("filter %d has a negative weight %v", m, w)
			}
			if w > 0 {
				nonZero++
			}
		}
		if nonZero == 0 {
			t.Errorf("filter %d is entirely zero — the bank does not cover the spectrum", m)
		}
	}
}

// TestMelFilterbank_SlaneyNormalisation pins the normalisation that makes the
// bank approximately energy-preserving: a wide high-frequency filter is scaled
// DOWN relative to a narrow low-frequency one, so white noise produces a flat
// mel spectrum rather than one rising with frequency.
func TestMelFilterbank_SlaneyNormalisation(t *testing.T) {
	bank := melFilterbank(128, fftSize, SampleRate)
	peak := func(filter []float64) float64 {
		out := 0.0
		for _, w := range filter {
			out = math.Max(out, w)
		}
		return out
	}
	low, high := peak(bank[5]), peak(bank[120])
	if !(high < low) {
		t.Errorf("peak of a high filter (%v) is not below a low one (%v); Slaney normalisation is missing", high, low)
	}
}

// TestExtract_ShapeAndNormalisation pins the contract the encoder depends on:
// one row per 10 ms, numMels columns, each column standardised over the
// utterance.
func TestExtract_ShapeAndNormalisation(t *testing.T) {
	const numMels = 128
	const seconds = 1.0
	samples := make([]float32, int(SampleRate*seconds))
	rng := rand.New(rand.NewSource(2))
	for i := range samples {
		samples[i] = float32(rng.NormFloat64() * 0.1)
	}

	feats := newFeatureExtractor(numMels).Extract(samples)

	wantFrames := 1 + len(samples)/windowStride
	if len(feats) != wantFrames {
		t.Fatalf("got %d frames, want %d (one per %d samples)", len(feats), wantFrames, windowStride)
	}
	for _, row := range feats {
		if len(row) != numMels {
			t.Fatalf("frame has %d mel bins, want %d", len(row), numMels)
		}
	}

	// Per-feature normalisation means each mel bin has ~zero mean and ~unit
	// variance across time.
	for m := 0; m < numMels; m++ {
		var sum float64
		for _, row := range feats {
			sum += float64(row[m])
		}
		if mean := sum / float64(len(feats)); math.Abs(mean) > 1e-3 {
			t.Fatalf("mel bin %d has mean %v after normalisation, want ~0", m, mean)
		}
	}
}

// TestExtract_IsFiniteOnSilence guards the log: a digitally silent recording
// must not produce -Inf features, which would poison every downstream matmul.
func TestExtract_IsFiniteOnSilence(t *testing.T) {
	feats := newFeatureExtractor(80).Extract(make([]float32, SampleRate/2))
	if len(feats) == 0 {
		t.Fatal("silence produced no frames")
	}
	for t2, row := range feats {
		for m, v := range row {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				t.Fatalf("frame %d bin %d is %v on silence", t2, m, v)
			}
		}
	}
}

// TestReflectPad_MirrorsEdges pins the padding mode torch.stft uses; a
// zero-pad instead would put an artificial edge transient in the first and
// last frames.
func TestReflectPad_MirrorsEdges(t *testing.T) {
	got := reflectPad([]float64{1, 2, 3, 4}, 2)
	want := []float64{3, 2, 1, 2, 3, 4, 3, 2}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// TestPaddedHannWindow_IsCentred pins the offset that would otherwise shift
// every feature by 3.5 ms against training.
func TestPaddedHannWindow_IsCentred(t *testing.T) {
	w := paddedHannWindow(windowSize, fftSize)
	if len(w) != fftSize {
		t.Fatalf("window length = %d, want %d", len(w), fftSize)
	}
	offset := (fftSize - windowSize) / 2
	for i := 0; i < offset; i++ {
		if w[i] != 0 || w[fftSize-1-i] != 0 {
			t.Fatalf("window is not zero-padded at %d", i)
		}
	}
	// A periodic Hann peaks at its midpoint.
	if peak := w[offset+windowSize/2]; math.Abs(peak-1) > 1e-9 {
		t.Errorf("window peak = %v, want 1", peak)
	}
}
