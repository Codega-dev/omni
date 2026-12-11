package parakeet

import "math"

// The preprocessing recipe Parakeet was trained with — NeMo's
// FilterbankFeatures defaults. These are not tuning knobs: they must match the
// training-time preprocessor exactly or the encoder receives features from a
// distribution it has never seen, which does not fail loudly. It degrades into
// plausible-looking nonsense, so every value here is pinned to the NeMo config
// rather than chosen.
const (
	windowSize   = 400 // 25 ms at 16 kHz
	windowStride = 160 // 10 ms at 16 kHz
	fftSize      = 512 // next power of two at or above windowSize
	preemphasis  = 0.97
	// logZeroGuard is NeMo's log_zero_guard_value (2^-24) with
	// log_zero_guard_type "add": log(x + guard), so a silent frame yields a
	// large negative number instead of -Inf.
	logZeroGuard = 1.0 / (1 << 24)
	// normEpsilon matches NeMo's per-feature normalisation, which adds it to
	// the standard deviation so a constant mel bin cannot divide by zero.
	normEpsilon = 1e-5
)

// featureExtractor turns 16 kHz mono samples into the log-mel features the
// encoder consumes. One extractor serves many recordings; it is stateless
// apart from the precomputed window, filterbank, and FFT plan.
//
// **invariant:** Extract returns a [frames][numMels] matrix — time-major, the
// layout the encoder's (batch, time, mel) input expects.
type featureExtractor struct {
	numMels int
	window  []float64
	filters [][]float64 // [numMels][fftSize/2+1]
	plan    *fftPlan
}

// newFeatureExtractor precomputes the Hann window and mel filterbank for a
// given number of mel bins (80 or 128, depending on the exported model).
func newFeatureExtractor(numMels int) *featureExtractor {
	return &featureExtractor{
		numMels: numMels,
		window:  paddedHannWindow(windowSize, fftSize),
		filters: melFilterbank(numMels, fftSize, SampleRate),
		plan:    newFFTPlan(fftSize),
	}
}

// Extract computes per-feature-normalised log-mel features for one recording.
func (f *featureExtractor) Extract(samples []float32) [][]float32 {
	signal := preemphasise(samples)
	// NeMo's STFT centres its windows (torch.stft center=True), reflect-padding
	// half a window at each end so the first frame is centred on sample zero.
	// Framing without it shifts every feature by 12.5 ms against training.
	padded := reflectPad(signal, fftSize/2)

	frames := 1 + len(signal)/windowStride
	out := make([][]float32, frames)

	frame := make([]float64, fftSize)
	re := make([]float64, fftSize)
	im := make([]float64, fftSize)
	power := make([]float64, fftSize/2+1)

	for t := range out {
		start := t * windowStride
		for i := range frame {
			frame[i] = 0
			if start+i < len(padded) {
				frame[i] = padded[start+i] * f.window[i]
			}
		}
		f.plan.powerSpectrum(frame, re, im, power)

		row := make([]float32, f.numMels)
		for m, filter := range f.filters {
			var sum float64
			for k, w := range filter {
				if w != 0 {
					sum += w * power[k]
				}
			}
			row[m] = float32(math.Log(sum + logZeroGuard))
		}
		out[t] = row
	}

	normalisePerFeature(out)
	return out
}

// preemphasise applies the first-order high-pass NeMo trains with, lifting the
// high frequencies that carry consonant detail.
func preemphasise(samples []float32) []float64 {
	out := make([]float64, len(samples))
	if len(samples) == 0 {
		return out
	}
	out[0] = float64(samples[0])
	for i := 1; i < len(samples); i++ {
		out[i] = float64(samples[i]) - preemphasis*float64(samples[i-1])
	}
	return out
}

// reflectPad mirrors n samples at each end, matching torch.stft's default
// pad_mode="reflect".
func reflectPad(x []float64, n int) []float64 {
	if len(x) == 0 {
		return make([]float64, 2*n)
	}
	out := make([]float64, 0, len(x)+2*n)
	for i := n; i > 0; i-- {
		out = append(out, x[min(i, len(x)-1)])
	}
	out = append(out, x...)
	for i := 1; i <= n; i++ {
		idx := len(x) - 1 - i
		if idx < 0 {
			idx = 0
		}
		out = append(out, x[idx])
	}
	return out
}

// paddedHannWindow is the periodic Hann window torch.hann_window produces —
// periodic, not symmetric, the convention STFT analysis assumes — centred
// inside a zero-padded frame of fftLen.
//
// The centring is not cosmetic. torch.stft pads a window shorter than n_fft on
// BOTH sides, so the analysis window sits 56 samples into each 512-sample
// frame. Placing it at offset zero instead would shift every feature 3.5 ms
// against training, which the encoder has no way to report.
func paddedHannWindow(winLen, fftLen int) []float64 {
	w := make([]float64, fftLen)
	offset := (fftLen - winLen) / 2
	for i := 0; i < winLen; i++ {
		w[offset+i] = 0.5 * (1 - math.Cos(2*math.Pi*float64(i)/float64(winLen)))
	}
	return w
}

// normalisePerFeature centres and scales each mel bin over the utterance —
// NeMo's normalize="per_feature". The standard deviation is the unbiased
// (n-1) estimator, matching torch.std's default; with short recordings the
// difference from the biased estimator is not negligible.
func normalisePerFeature(feats [][]float32) {
	if len(feats) == 0 {
		return
	}
	bins := len(feats[0])
	for m := 0; m < bins; m++ {
		var sum float64
		for _, row := range feats {
			sum += float64(row[m])
		}
		mean := sum / float64(len(feats))

		var sq float64
		for _, row := range feats {
			d := float64(row[m]) - mean
			sq += d * d
		}
		std := 0.0
		if len(feats) > 1 {
			std = math.Sqrt(sq / float64(len(feats)-1))
		}
		std += normEpsilon

		for _, row := range feats {
			row[m] = float32((float64(row[m]) - mean) / std)
		}
	}
}

// Slaney mel scale constants, as librosa defines them (htk=False). Parakeet's
// filterbank comes from librosa.filters.mel, so the HTK formula — the one most
// references quote — would build a subtly different bank.
const (
	melFSp       = 200.0 / 3
	melMinLogHz  = 1000.0
	melMinLogMel = melMinLogHz / melFSp
)

var melLogStep = math.Log(6.4) / 27.0

func hzToMel(f float64) float64 {
	if f >= melMinLogHz {
		return melMinLogMel + math.Log(f/melMinLogHz)/melLogStep
	}
	return f / melFSp
}

func melToHz(m float64) float64 {
	if m >= melMinLogMel {
		return melMinLogHz * math.Exp(melLogStep*(m-melMinLogMel))
	}
	return m * melFSp
}

// melFilterbank builds librosa's triangular mel filters with Slaney
// normalisation (each filter scaled by its bandwidth, so the bank is
// approximately energy-preserving regardless of how wide a band is).
func melFilterbank(numMels, nFFT, sampleRate int) [][]float64 {
	bins := nFFT/2 + 1
	fftFreqs := make([]float64, bins)
	for i := range fftFreqs {
		fftFreqs[i] = float64(i) * float64(sampleRate) / float64(nFFT)
	}

	// numMels+2 band edges: each filter spans one edge to the one two along.
	edges := make([]float64, numMels+2)
	melMax := hzToMel(float64(sampleRate) / 2)
	for i := range edges {
		edges[i] = melToHz(melMax * float64(i) / float64(numMels+1))
	}

	filters := make([][]float64, numMels)
	for m := range filters {
		row := make([]float64, bins)
		lo, mid, hi := edges[m], edges[m+1], edges[m+2]
		enorm := 2.0 / (hi - lo)
		for k, f := range fftFreqs {
			var w float64
			switch {
			case f >= lo && f <= mid && mid > lo:
				w = (f - lo) / (mid - lo)
			case f > mid && f <= hi && hi > mid:
				w = (hi - f) / (hi - mid)
			}
			row[k] = w * enorm
		}
		filters[m] = row
	}
	return filters
}
